package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"ayugram-server/httpapi"
	"ayugram-server/recorder"
	"ayugram-server/store"
)

const portSetting = "port" // where the service listened last

func (a *app) recorder() *recorder.Service {
	return &recorder.Service{Store: a.store, Log: slog.Default(), Limits: recorder.DefaultLimits(), Telegram: a.telegram, Version: Version}
}

// serve runs the service. If ask is set, a person is there who can set it up
// first.
func (a *app) serve(ctx context.Context, o *serviceOptions, ask bool) error {
	if o.bad != nil {
		return o.bad
	}
	unlock, err := a.store.Lock()
	// Other commands take the lock for a moment, to see whether we are running.
	for end := time.Now().Add(2 * time.Second); errors.Is(err, store.ErrInUse) && time.Now().Before(end); unlock, err = a.store.Lock() {
		time.Sleep(50 * time.Millisecond)
	}
	if errors.Is(err, store.ErrInUse) {
		return fmt.Errorf("%w (%s). To add an account to it, use: ayugram-server login", err, a.dir)
	}
	if err != nil {
		return err
	}
	defer unlock()

	// Before any question: a problem here would come too late after a login.
	cert, _, err := a.certificate(ctx)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", o.listen)
	if err != nil {
		return fmt.Errorf("the address %q cannot be used, choose another one with -listen: %w", o.listen, err)
	}
	defer l.Close()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if err := a.store.Update(ctx, func(t *store.Tx) error { return t.PutSetting(portSetting, port) }); err != nil {
		return err
	}

	if ask {
		if err := a.firstLogin(ctx); err != nil {
			return err
		}
	}
	if err := a.hints(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	slog.Info("ayugram-server is running", "version", Version, "data", a.dir, "listen", l.Addr().String())
	r := a.recorder()
	r.Limits = o.limits
	errs := make(chan error, 3)
	go func() { errs <- r.Run(ctx) }()
	go func() { errs <- httpapi.New(a.store, cert, Version).Serve(ctx, l) }()
	go func() {
		var err error
		if ask { // the account is recorded meanwhile
			err = a.firstLink(ctx)
		}
		if err == nil {
			<-ctx.Done()
		}
		errs <- err
	}()
	err = <-errs // all of them run until ctx ends, or one of them fails
	cancel()
	err = errors.Join(err, <-errs, <-errs)
	slog.Info("ayugram-server has stopped")
	return err
}

// certificate allows only one command at a time to create the certificate.
func (a *app) certificate(ctx context.Context) (cert tls.Certificate, pin [32]byte, err error) {
	err = a.store.Update(ctx, func(*store.Tx) (err error) {
		cert, pin, err = httpapi.Certificate(a.dir)
		return err
	})
	return cert, pin, err
}

// firstLogin asks for an account if there is none.
func (a *app) firstLogin(ctx context.Context) error {
	accounts, err := a.store.Accounts(ctx)
	if err != nil || len(accounts) > 0 {
		return err
	}
	a.ui.Say(welcome)
	return a.login(ctx)
}

// firstLink creates a link if there is none.
func (a *app) firstLink(ctx context.Context) error {
	devices, err := a.store.Devices(ctx)
	if err != nil || len(devices) > 0 {
		return err
	}
	if err := a.link(ctx, "", "AyuGram"); err != nil {
		return err
	}
	a.ui.Say("The server keeps running now. Press Ctrl+C to stop it. The next start asks nothing.")
	return nil
}

// hints says what to do if something is missing and nobody can be asked.
func (a *app) hints(ctx context.Context) error {
	accounts, err := a.store.Accounts(ctx)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		slog.Warn("no Telegram account is connected yet. Open a terminal and run: ayugram-server login", "data", a.dir)
	}
	for _, v := range accounts {
		if v.State == store.StateLoginRequired {
			slog.Warn("this account needs a new login. Run: ayugram-server login", "account", v.UserID, "reason", v.Note)
		}
	}
	return nil
}
