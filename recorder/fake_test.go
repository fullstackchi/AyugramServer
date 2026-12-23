package recorder

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"

	"ayugram-server/faketg"
	"ayugram-server/store"
)

// fake is the small Telegram of package faketg.
type fake struct {
	*faketg.Telegram
	t testing.TB
}

func newFake(t testing.TB) *fake {
	telegram, stop := faketg.New(func(err error) { t.Error(err) })
	f := &fake{telegram, t}
	t.Cleanup(func() { stop(); f.checkCalls() })
	return f
}

func rpc(code int, message string) error { return tgerr.New(code, message) }

const (
	alice    = faketg.Alice
	bot      = faketg.Bot
	apiHash  = faketg.APIHash
	codeHash = faketg.CodeHash
)

// TestFakeNoticesCalls shows that checkCalls would find a forbidden call.
func TestFakeNoticesCalls(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	client := telegram.NewClient(11, apiHash, f.Options) // without our middlewares
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client.Run(ctx, func(ctx context.Context) error {
		_, err := client.API().AccountUpdateStatus(ctx, false)
		return err
	})
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if !slices.ContainsFunc(f.Calls, func(c faketg.Call) bool { return strings.HasPrefix(c.Method, "account.updateStatus") }) {
		t.Error("the call was not noticed")
	}
	f.Calls = nil
}

// checkCalls makes sure that nothing unexpected reached Telegram, also not from
// inside gotd.
func (f *fake) checkCalls() {
	setup := []string{"help.getConfig", "auth.importAuthorization"}
	for _, c := range f.Calls {
		if !slices.Contains(recording, c.Method) && !slices.Contains(signingIn, c.Method) && !slices.Contains(setup, c.Method) {
			f.t.Errorf("Telegram received %s", c.Method)
		}
	}
}

// logs collects log lines, and checks at the end that no secret is in them.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newLog(t testing.TB) (*slog.Logger, *logs) {
	l := &logs{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log("log of the server:\n" + l.String())
		}
		for _, secret := range []string{apiHash, "12345", "hunter2", secretText, hex.EncodeToString([]byte(apiHash))} {
			if strings.Contains(l.String(), secret) {
				t.Errorf("the log contains %q", secret)
			}
		}
	})
	return slog.New(slog.NewTextHandler(l, nil)), l
}

const secretText = "SECRET-TEXT"

func openStore(t testing.TB, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// script answers questions in order. Functions are called first.
func script(t testing.TB, said io.Writer, answers ...any) Terminal {
	return Terminal{
		Say: func(s string) { fmt.Fprintln(said, "SAY", s) },
		Ask: func(ctx context.Context, q string, secret bool) (string, error) {
			fmt.Fprintln(said, "ASK", q, secret)
			for len(answers) > 0 {
				a := answers[0]
				answers = answers[1:]
				switch a := a.(type) {
				case string:
					return a, nil
				case error:
					return "", a
				case func():
					a()
				}
			}
			t.Errorf("unexpected question: %s", q)
			return "", io.EOF
		},
	}
}

func (f *fake) login(s *store.Store, ui Terminal) (int64, error) {
	return f.loginWithin(40*time.Second, s, ui)
}

func (f *fake) loginWithin(d time.Duration, s *store.Store, ui Terminal) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return Login(ctx, s, LoginOptions{APIID: 11, APIHash: apiHash, Version: "test", Telegram: f.Options}, ui)
}

// mustLogin connects a person in the simplest way.
func (f *fake) mustLogin(s *store.Store, phone string) {
	f.t.Helper()
	if _, err := f.login(s, script(f.t, io.Discard, phone, "12345")); err != nil {
		f.t.Fatal(err)
	}
}
