// Package app is the command line of ayugram-server.
package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gotd/td/telegram"
	"golang.org/x/term"

	"ayugram-server/recorder"
	"ayugram-server/store"
)

const Version = "0.1.0"

const usage = `ayugram-server keeps deleted and edited Telegram messages for your AyuGram.

Usage: ayugram-server [command] [options]

Without a command it runs the service. The first time, in a terminal, it asks
everything that it needs.

Commands:
  login     connect a Telegram account
  logout    end the login of an account; its saved messages stay
  link      create a connection link for one more AyuGram
  devices   list the AyuGrams that have a link
  revoke    make the link of one device invalid
  status    show accounts, saved data and problems
  run       run the service and never ask anything
  version   show the version

"ayugram-server <command> -h" shows the options of a command.
`

type app struct {
	telegram telegram.Options
	out      io.Writer
	ui       recorder.Terminal
	terminal bool // somebody can answer questions
	store    *store.Store
	dir      string
}

// Main returns the exit code. The options say how to reach Telegram; the zero
// value is the real one.
func Main(args []string, t telegram.Options) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // a second Ctrl+C ends the program at once
	// In the system log, a terminal and Docker alike.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	a := &app{telegram: t, out: os.Stdout, ui: terminalUI()}
	a.terminal = term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))

	command := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
		command = "help"
	}
	err := a.run(ctx, command, args)
	if a.store != nil {
		err = errors.Join(err, a.store.Close())
	}
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage): // the flag package has explained it
		return 2
	case ctx.Err() != nil:
		fmt.Fprintln(os.Stderr, "\nStopped.")
		return 1
	}
	fmt.Fprintf(os.Stderr, "Error: %v.\n", strings.TrimSuffix(err.Error(), "."))
	return 1
}

var errUsage = errors.New("wrong usage")

func (a *app) run(ctx context.Context, command string, args []string) error {
	flags := flag.NewFlagSet("ayugram-server "+command, flag.ContinueOnError)
	dir := flags.String("data", env("AYUGRAM_DATA", defaultDir()), "folder with all data; environment: AYUGRAM_DATA")
	parse := func(positional int, name string) error {
		if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
			return err
		} else if err != nil {
			return errUsage
		}
		if flags.NArg() > positional {
			return fmt.Errorf("unexpected %q", flags.Arg(positional))
		}
		if flags.NArg() < positional {
			return fmt.Errorf("%s is missing: ayugram-server %s [options] %s", name, command, name)
		}
		return a.open(ctx, *dir, command == "" || command == "run" || command == "login")
	}
	switch command {
	case "", "run":
		o := serviceFlags(flags)
		if err := parse(0, ""); err != nil {
			return err
		}
		return a.serve(ctx, o, command == "" && a.terminal)
	case "login":
		if err := parse(0, ""); err != nil {
			return err
		}
		return a.loginCommand(ctx)
	case "logout":
		if err := parse(1, "<account id>"); err != nil {
			return err
		}
		return a.logout(ctx, flags.Arg(0))
	case "link":
		address := flags.String("address", "", "how your computer reaches this server, for example 203.0.113.5 or example.org:8443")
		name := flags.String("name", "AyuGram", "name of the device, for your own list")
		if err := parse(0, ""); err != nil {
			return err
		}
		return a.link(ctx, *address, *name)
	case "devices":
		if err := parse(0, ""); err != nil {
			return err
		}
		return a.devices(ctx)
	case "revoke":
		if err := parse(1, "<device id>"); err != nil {
			return err
		}
		return a.revoke(ctx, flags.Arg(0))
	case "status":
		if err := parse(0, ""); err != nil {
			return err
		}
		return a.status(ctx)
	case "version":
		fmt.Fprintln(a.out, Version)
		return nil
	case "help":
		fmt.Fprint(a.out, usage)
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("there is no command %q", command)
}

func env(name, missing string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return missing
}

const systemDir = "/var/lib/ayugram-server" // of the systemd unit

func defaultDir() string {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat(systemDir); err == nil {
			return systemDir
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "share", "ayugram-server")
		}
	}
	if dir, err := os.UserCacheDir(); err == nil && runtime.GOOS == "windows" { // %LocalAppData%
		return filepath.Join(dir, "ayugram-server")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "ayugram-server")
	}
	return "ayugram-server-data"
}

const firstStart = 15 * time.Second

// open opens the data folder. Only some commands may create it, because a
// mistyped folder would otherwise look like an empty server.
func (a *app) open(ctx context.Context, dir string, create bool) (err error) {
	if a.dir, err = filepath.Abs(dir); err != nil {
		return err
	}
	if err := checkOwner(a.dir); err != nil {
		return err
	}
	missing := func(path string) bool {
		_, err := os.Stat(path)
		return errors.Is(err, os.ErrNotExist)
	}
	// A folder without data may belong to a service that is just starting for
	// the first time.
	for end := time.Now().Add(firstStart); !create && missing(filepath.Join(a.dir, store.FileName)); time.Sleep(50 * time.Millisecond) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if missing(a.dir) || time.Now().After(end) {
			return fmt.Errorf("there is no data in %s. Use -data to name another folder", a.dir)
		}
	}
	type result struct {
		store *store.Store
		err   error
	}
	done := make(chan result, 1)
	go func() {
		s, err := store.Open(a.dir)
		done <- result{s, err}
	}()
	slow := time.After(openSlow)
	for {
		select {
		case r := <-done:
			if a.store = r.store; r.err != nil {
				return fmt.Errorf("the data folder %s cannot be used: %w", a.dir, r.err)
			}
			return nil
		case <-slow:
			fmt.Fprintln(os.Stderr, "Waiting for the database: another program is using it, or it is being upgraded.")
		case <-ctx.Done():
			// Usually the program ends now. An unfinished upgrade changes nothing.
			go func() {
				if r := <-done; r.store != nil {
					r.store.Close()
				}
			}()
			return ctx.Err()
		}
	}
}

const openSlow = 3 * time.Second

// size is a number of bytes on the command line.
type size struct{ value *int64 }

var units = []struct {
	name  string
	bytes int64
}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}}

func (s size) String() string {
	if s.value == nil {
		return ""
	}
	return sizeText(*s.value)
}

func (s size) Set(text string) error {
	number, unit := strings.ToUpper(strings.ReplaceAll(text, " ", "")), int64(1)
	for _, u := range units {
		if n, ok := strings.CutSuffix(number, u.name); ok {
			number, unit = n, u.bytes
			break
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil || n < 0 || n > 1<<60/unit {
		return errors.New("write it like 500MB or 2GB")
	}
	*s.value = n * unit
	return nil
}

func sizeText(n int64) string {
	for _, u := range units {
		if n >= u.bytes && u.bytes > 1 {
			return strings.Replace(strconv.FormatFloat(float64(n)/float64(u.bytes), 'f', 1, 64), ".0", "", 1) + u.name
		}
	}
	return strconv.FormatInt(n, 10) + "B"
}

type serviceOptions struct {
	listen string
	limits recorder.Limits
	bad    error // from the environment
}

// serviceFlags defines every setting, once as a flag and once as an
// environment variable.
func serviceFlags(f *flag.FlagSet) *serviceOptions {
	o := &serviceOptions{limits: recorder.DefaultLimits()}
	setting := func(v flag.Value, name, help string) {
		variable := "AYUGRAM_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		if text := os.Getenv(variable); text != "" {
			if err := v.Set(text); err != nil && o.bad == nil {
				o.bad = fmt.Errorf("%s=%q: %w", variable, text, err)
			}
		}
		f.Var(v, name, help+"; environment: "+variable)
	}
	o.listen = ":8443"
	setting((*text)(&o.listen), "listen", "address and port for AyuGram")
	setting(size{&o.limits.File}, "max-file", "larger files are not saved")
	setting(size{&o.limits.BroadcastFile}, "max-channel-file", "the same for files in broadcast channels")
	setting(days{&o.limits.Keep}, "keep-days", "how long files are kept if nothing happens to their message")
	setting(size{&o.limits.Budget}, "max-storage", "space for these files together")
	setting(size{&o.limits.LargeFile}, "large-file", "files above this size are dropped first when the space is used up")
	setting(size{&o.limits.MinFree}, "min-free", "downloads stop when the disk has less free space")
	return o
}

type text string

func (t *text) String() string { return string(*t) }

func (t *text) Set(s string) error {
	*t = text(s)
	return nil
}

type days struct{ value *time.Duration }

func (d days) String() string {
	if d.value == nil {
		return ""
	}
	return strconv.Itoa(int(*d.value / (24 * time.Hour)))
}

func (d days) Set(s string) error {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 36500 {
		return errors.New("write a number of days")
	}
	*d.value = time.Duration(n) * 24 * time.Hour
	return nil
}
