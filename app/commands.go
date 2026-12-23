package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tgerr"

	"ayugram-server/recorder"
	"ayugram-server/store"
	"ayugram-server/wire"
)

const welcome = `Welcome to ayugram-server.

It connects to your own Telegram account and keeps messages that others delete
or edit. Telegram's rules for programs do not allow keeping disappearing
messages, and Telegram watches accounts that use unofficial programs. An
account can be limited or banned. Use it at your own risk.

You need an API id and an API hash:
  1. Open https://my.telegram.org and log in with your phone number.
  2. Open "API development tools" and create an application. Any name will do.
  3. Copy "App api_id" and "App api_hash" from there.

Press Ctrl+C at any time to stop. Nothing is saved before the login is complete.
`

var apiHash = regexp.MustCompile(`^[0-9a-f]{32}$`)

// askAPI asks for the API id and hash. Those of the last login can be kept.
func (a *app) askAPI(ctx context.Context, ui recorder.Terminal) (id int, hash string, err error) {
	oldID, oldHash, err := a.store.LastAPI(ctx)
	if err != nil {
		return 0, "", err
	}
	question := "API id"
	if oldID != 0 {
		question = fmt.Sprintf("API id (press Enter to use %d again)", oldID)
	}
	for id == 0 {
		answer, err := ui.Ask(ctx, question, false)
		if err != nil {
			return 0, "", err
		}
		answer = strings.TrimSpace(answer)
		n, err := strconv.ParseInt(answer, 10, 32)
		switch {
		case answer == "" && oldID != 0, int(n) == oldID && oldID != 0:
			return oldID, oldHash, nil
		case apiHash.MatchString(strings.ToLower(answer)):
			ui.Say("This looks like the API hash. The API id comes first. It has only digits.")
		case err != nil || n <= 0:
			ui.Say("The API id is a number, for example 1234567.")
		default:
			id = int(n)
		}
	}
	for {
		answer, err := ui.Ask(ctx, "API hash (it stays invisible while you type or paste)", true)
		if err != nil {
			return 0, "", err
		}
		hash = strings.ToLower(strings.TrimSpace(answer))
		if apiHash.MatchString(hash) {
			return id, hash, nil
		}
		ui.Say(fmt.Sprintf("The API hash has 32 characters, only digits and the letters a to f. This was %d characters long.", len(hash)))
	}
}

// login connects an account. A wrong API id or hash shows only at the first
// request, so it can be corrected here.
func (a *app) login(ctx context.Context) error {
	ui, show, err := hiddenUI(ctx, a.ui)
	if err != nil {
		return err
	}
	defer show()
	for try := 1; ; try++ {
		id, hash, err := a.askAPI(ctx, ui)
		if err != nil {
			return err
		}
		account, err := recorder.Login(ctx, a.store, recorder.LoginOptions{APIID: id, APIHash: hash, Version: Version, Telegram: a.telegram}, ui)
		if errors.Is(err, recorder.ErrAPI) && try < 3 {
			ui.Say("This did not work: " + err.Error() + ".")
			continue
		}
		if err != nil {
			return err
		}
		accounts, err := a.store.Accounts(ctx)
		if err != nil {
			return err
		}
		for _, v := range accounts {
			if v.UserID == account {
				ui.Say(fmt.Sprintf("Connected: %s (%d). In Telegram, Settings, Devices, you see it as \"ayugram-server\".", printable(v.Name), account))
			}
		}
		return nil
	}
}

func (a *app) loginCommand(ctx context.Context) error {
	if !a.terminal {
		return errors.New("a login needs a terminal, because it asks for a code. With Docker, use: docker exec -it")
	}
	accounts, err := a.store.Accounts(ctx)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		a.ui.Say(welcome)
	}
	if err := a.login(ctx); err != nil {
		return err
	}
	devices, err := a.store.Devices(ctx)
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		if err := a.link(ctx, "", "AyuGram"); err != nil {
			return err
		}
	}
	if running, err := a.running(); err != nil {
		return err
	} else if running {
		a.ui.Say("The running service uses the account within a few seconds.")
	} else {
		a.ui.Say("The service is not running with the folder " + a.dir + ". Start it, for example with: ayugram-server run")
	}
	return nil
}

func (a *app) running() (bool, error) {
	unlock, err := a.store.Lock()
	if errors.Is(err, store.ErrInUse) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	unlock()
	return false, nil
}

// logout is done by whoever holds the lock: the service, or this command.
func (a *app) logout(ctx context.Context, arg string) error {
	account, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		return errors.New("the account is a number. \"ayugram-server status\" shows it")
	}
	var found bool
	err = a.store.Update(ctx, func(t *store.Tx) (err error) {
		found, err = t.RequestLogout(account)
		return err
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the account %d is not connected", account)
	}
	fmt.Fprintln(a.out, "Ending the login...")
	const patience = 90 * time.Second
	for end := time.Now().Add(patience); time.Now().Before(end); {
		session, err := a.session(ctx, account)
		if err != nil {
			return err
		}
		if session == nil {
			fmt.Fprintln(a.out, "Logged out. The saved messages stay, and AyuGram can still load them.")
			return nil
		}
		unlock, err := a.store.Lock()
		if err == nil { // no service is running, and none can start now
			err = a.recorder().LogOut(ctx, *session)
			unlock()
			if d, ok := tgerr.AsFloodWait(err); ok {
				return fmt.Errorf("Telegram asks to wait %s before the login can be ended. The service does it when it runs. You can also end the session \"ayugram-server\" in Telegram, Settings, Devices", d)
			}
			if err != nil {
				return fmt.Errorf("Telegram could not be reached. The service tries again when it runs. You can also end the session \"ayugram-server\" in Telegram, Settings, Devices: %w", err)
			}
			continue
		}
		if !errors.Is(err, store.ErrInUse) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("the service has not ended the login yet. It keeps trying. Look at \"ayugram-server status\" later")
}

func (a *app) session(ctx context.Context, account int64) (*store.Session, error) {
	list, err := a.store.Sessions(ctx)
	for _, v := range list {
		if v.Account == account {
			return &v, err
		}
	}
	return nil, err
}

// link creates a device and shows its link once.
func (a *app) link(ctx context.Context, address, name string) error {
	name = strings.TrimSpace(printable(name))
	if name == "" || len([]rune(name)) > 64 {
		return errors.New("the name of a device has 1 to 64 characters")
	}
	port := 8443
	if text, err := a.store.Setting(ctx, portSetting); err != nil {
		return err
	} else if n, err := strconv.Atoi(text); err == nil {
		port = n
	}
	_, pin, err := a.certificate(ctx)
	if err != nil {
		return err
	}
	guess := guessAddress()
	parse := func(text string) (wire.Link, error) {
		host, number, err := splitAddress(text, port)
		if err != nil {
			return wire.Link{}, err
		}
		l, err := wire.NewLink(host, number, pin, [32]byte{})
		if err != nil {
			return wire.Link{}, fmt.Errorf("%q is not an IP address or a host name", text)
		}
		return l, nil
	}
	var l wire.Link
	switch {
	case address != "":
		if l, err = parse(address); err != nil {
			return err
		}
	case !a.terminal:
		return errors.New("name the address of this server: ayugram-server link -address 203.0.113.5")
	default:
		a.ui.Say("\nNow the link for AyuGram. How does your computer reach this server?\nUsually this is the public IP address of the server.")
		question := "Address of this server"
		if guess != "" {
			question += " (press Enter for " + guess + ")"
		}
		for {
			answer, err := a.ui.Ask(ctx, question, false)
			if err != nil {
				return err
			}
			if answer = strings.TrimSpace(answer); answer == "" {
				if answer = guess; guess == "" {
					continue
				}
			}
			if l, err = parse(answer); err == nil {
				break
			}
			a.ui.Say("This does not work: " + err.Error() + ".")
		}
	}
	err = a.store.Update(ctx, func(t *store.Tx) (err error) {
		l.Token, err = t.AddDevice(name)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, `
Copy this link into AyuGram. Treat it like a password: whoever has it can read
your saved messages. It is shown only once and works for one AyuGram.

%s

If AyuGram cannot connect, allow TCP port %d in the firewall of the server.
`, l, l.Port)
	return nil
}

// splitAddress accepts a host with or without a port, and an IPv6 address with
// or without brackets.
func splitAddress(text string, port int) (string, int, error) {
	text = strings.TrimSpace(text)
	if _, err := netip.ParseAddr(text); err == nil {
		return text, port, nil
	}
	host, number, err := net.SplitHostPort(text)
	if err != nil {
		return strings.TrimSuffix(strings.TrimPrefix(text, "["), "]"), port, nil
	}
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n > 65535 {
		return "", 0, fmt.Errorf("%q is not a port", number)
	}
	return host, n, nil
}

// Addresses that a provider or a VPN such as Tailscale gives out. Nobody else can
// reach them.
var shared = net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

// guessAddress prefers a public address. In a container there is no useful one.
func guessAddress() string {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return ""
	}
	list, _ := net.InterfaceAddrs()
	private := ""
	for _, v := range list {
		n, ok := v.(*net.IPNet)
		if !ok || n.IP.To4() == nil || !n.IP.IsGlobalUnicast() {
			continue
		}
		if !n.IP.IsPrivate() && !shared.Contains(n.IP) {
			return n.IP.String()
		}
		if private == "" {
			private = n.IP.String()
		}
	}
	return private
}

func (a *app) devices(ctx context.Context) error {
	list, err := a.store.Devices(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(a.out, "No device has a link yet. Create one with: ayugram-server link")
	}
	for _, d := range list {
		fmt.Fprintf(a.out, "%d  %s  (created %s)\n", d.ID, printable(d.Name), d.Created.Format(time.DateTime))
	}
	return nil
}

func (a *app) revoke(ctx context.Context, arg string) error {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		return errors.New("the device is a number. \"ayugram-server devices\" shows it")
	}
	var found bool
	err = a.store.Update(ctx, func(t *store.Tx) (err error) {
		found, err = t.RemoveDevice(id)
		return err
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("there is no device %d", id)
	}
	fmt.Fprintln(a.out, "The link of this device no longer works.")
	return nil
}

func (a *app) status(ctx context.Context) error {
	running, err := a.running()
	if err != nil {
		return err
	}
	accounts, err := a.store.Accounts(ctx)
	if err != nil {
		return err
	}
	if running {
		fmt.Fprintf(a.out, "Service: running\nData: %s\n", a.dir)
	} else {
		fmt.Fprintf(a.out, "Service: NOT RUNNING, nothing is being saved\nData: %s\n", a.dir)
	}
	if len(accounts) == 0 {
		fmt.Fprintln(a.out, "\nNo Telegram account is connected. Run: ayugram-server login")
	}
	for _, v := range accounts {
		state := map[string]string{
			store.StateOK:            "connected",
			store.StateConnecting:    "Telegram cannot be reached at the moment",
			store.StateLoginRequired: "LOGIN REQUIRED. " + v.Note + " To connect it again, run: ayugram-server login",
			store.StateFrozen:        "FROZEN. " + v.Note,
		}[v.State]
		if !running && (v.State == store.StateOK || v.State == store.StateConnecting) {
			state = "waits for the service"
		}
		if session, err := a.session(ctx, v.UserID); err != nil {
			return err
		} else if session != nil && session.Logout {
			state = "is being logged out"
		}
		fmt.Fprintf(a.out, "\n%s (%d)\n  State: %s\n", printable(v.Name), v.UserID, state)
		if position, found, err := a.store.UpdateState(ctx, v.UserID); err != nil {
			return err
		} else if found {
			fmt.Fprintf(a.out, "  Last news from Telegram: %s\n", time.Unix(int64(position.Date), 0).Format(time.DateTime))
		}
		if v.Alive > 0 {
			at := time.Unix(v.Alive, 0)
			fmt.Fprintf(a.out, "  Last sign of life: %s (%s ago)\n", at.Format(time.DateTime), max(time.Since(at), 0).Truncate(time.Minute).String())
		}
		files, bytes, err := a.store.Waiting(ctx, v.UserID)
		if err != nil {
			return err
		}
		stories, err := a.store.Stories(ctx, v.UserID)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "  Deleted and edited messages saved: %d\n  Files to download: %d (%s)\n", v.LastSeq-int64(stories.Events), files, sizeText(bytes))
		if stories.Stories+stories.Open > 0 {
			fmt.Fprintf(a.out, "  Your stories with saved viewers: %d (%d viewers), still being watched: %d\n", stories.Stories, stories.Viewers, stories.Open)
		}
	}
	files, bytes, kept, err := a.store.Files(ctx)
	if err != nil {
		return err
	}
	free, err := a.store.FreeSpace()
	if err != nil {
		return err
	}
	database, err := a.store.Size()
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "\nMessages: %s (all of them are kept)\nFiles: %d (%s), of these %s belong to deleted or edited messages\nFree disk space: %s\n",
		sizeText(database), files, sizeText(bytes), sizeText(kept), sizeText(free))
	if free < recorder.LowSpace(recorder.DefaultLimits()) {
		fmt.Fprintln(a.out, "WARNING: the disk is getting full. When it is full, no message can be saved any more.")
	}
	return nil
}

// printable removes characters with which a name could change the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if strconv.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}
