package recorder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"

	"ayugram-server/faketg"
	"ayugram-server/store"
)

func sentBy(t tg.AuthSentCodeTypeClass, next tg.AuthCodeTypeClass, timeout int) *tg.AuthSentCode {
	c := &tg.AuthSentCode{Type: t, PhoneCodeHash: codeHash}
	if next != nil {
		c.SetNextType(next)
	}
	if timeout > 0 {
		c.SetTimeout(timeout)
	}
	return c
}

func inApp() *tg.AuthSentCode { return sentBy(&tg.AuthSentCodeTypeApp{Length: 5}, nil, 0) }

func TestLogin(t *testing.T) {
	emailCode := &tg.AuthSentCodeTypeEmailCode{EmailPattern: "a***@example.com", Length: 6}
	emailCode.SetResetAvailablePeriod(0)
	pendingReset := &tg.AuthSentCodeTypeEmailCode{EmailPattern: "a***@example.com", Length: 6}
	pendingReset.SetResetPendingDate(int(time.Now().Add(72 * time.Hour).Unix()))
	word := &tg.AuthSentCodeTypeSMSWord{}
	word.SetBeginning("ba")
	fail := func(method string, errs ...error) func(f *fake) {
		return func(f *fake) { f.FailNext(method, errs...) }
	}
	wait := func(d time.Duration) func() { return func() { time.Sleep(d) } }
	const signIn, sendCode, password = "auth.signIn", "auth.sendCode", "auth.checkPassword"

	broken := errors.New("the connection broke")
	for _, c := range []struct {
		name    string
		person  func(f *fake, p *faketg.Person)
		prepare func(f *fake)
		answers []any
		says    []string       // must be shown, in this order
		err     string         // must be in the error; empty means success
		calls   map[string]int // exact numbers of requests
	}{
		{name: "code with spaces", answers: []any{"12 3-45"}, says: []string{"Open Telegram", "Never send this code"}, calls: map[string]int{sendCode: 1, signIn: 1}},
		{name: "input that cannot be a code is not sent", answers: []any{"abc", "123", "", "12345"}, says: []string{"5 digits"}, calls: map[string]int{signIn: 1}},
		{name: "wrong code", answers: []any{"99999", "12345"}, says: []string{"This code is wrong"}, calls: map[string]int{sendCode: 1, signIn: 2}},
		{name: "too many wrong codes", answers: []any{"99991", "99992", "99993", "99994"}, err: "too many wrong tries", calls: map[string]int{sendCode: 1, signIn: 4}},
		{name: "expired code", prepare: fail(signIn, rpc(400, "PHONE_CODE_EXPIRED")), answers: []any{"12345", "", "12345"}, says: []string{"has expired", "Open Telegram"}, calls: map[string]int{sendCode: 2, signIn: 2}},
		{
			name: "codes that always expire", prepare: fail(signIn, rpc(400, "PHONE_CODE_EXPIRED"), rpc(400, "PHONE_CODE_EXPIRED"), rpc(400, "PHONE_CODE_EXPIRED")),
			answers: []any{"12345", "", "12345", "", "12345"}, err: "expired several times", calls: map[string]int{sendCode: 3, signIn: 3},
		},
		{
			name: "resend", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeApp{Length: 5}, &tg.AuthCodeTypeSMS{}, 2), sentBy(&tg.AuthSentCodeTypeSMS{Length: 5}, nil, 0)}
			},
			answers: []any{"resend", wait(2100 * time.Millisecond), "Resend ", "resend", "12345"},
			says:    []string{"A new code can be sent in", "by SMS", "no other way"}, calls: map[string]int{sendCode: 1, "auth.resendCode": 1, signIn: 1},
		},
		{
			name: "resend is not possible", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeApp{Length: 5}, &tg.AuthCodeTypeSMS{}, 0)}
			},
			prepare: fail("auth.resendCode", rpc(406, "SEND_CODE_UNAVAILABLE")), answers: []any{"resend", "12345"}, says: []string{"no other way"}, calls: map[string]int{signIn: 1},
		},
		{
			name: "call", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeMissedCall{Prefix: "+4420", Length: 5}, nil, 0)}
			}, answers: []any{"12345"}, says: []string{"last 5 digits", "+4420"},
		},
		{
			name: "word", person: func(f *fake, p *faketg.Person) {
				p.Code = "ba nana"
				p.Sent = []tg.AuthSentCodeClass{sentBy(word, nil, 0)}
			}, answers: []any{"ba nana"}, says: []string{`"ba"`},
		},
		{name: "password", person: func(f *fake, p *faketg.Person) { f.SetPassword(p, "hunter2", "a card game") }, answers: []any{"12345", "wrong", "hunter2"}, says: []string{"hint: a card game", "password is wrong"}, calls: map[string]int{signIn: 1, password: 2}},
		{
			name: "too many wrong passwords", person: func(f *fake, p *faketg.Person) { f.SetPassword(p, "hunter2", "") },
			answers: []any{"12345", "w1", "w2", "w3", "w4"}, err: "too many wrong tries", calls: map[string]int{password: 4},
		},
		{
			name: "old password parameters", person: func(f *fake, p *faketg.Person) { f.SetPassword(p, "hunter2", "") },
			prepare: fail(password, rpc(400, "SRP_ID_INVALID")), answers: []any{"12345", "hunter2"}, calls: map[string]int{password: 2},
		},
		{
			name: "too many passwords", person: func(f *fake, p *faketg.Person) { f.SetPassword(p, "hunter2", "") },
			prepare: fail(password, rpc(420, "FLOOD_WAIT_7200")), answers: []any{"12345", "hunter2"}, err: "wait 2 hours", calls: map[string]int{password: 1},
		},
		{name: "wait before the code", prepare: fail(sendCode, rpc(420, "FLOOD_WAIT_86400")), err: "wait 24 hours", calls: map[string]int{sendCode: 1}},
		{name: "wait after the code", prepare: fail(signIn, rpc(420, "FLOOD_WAIT_60")), answers: []any{"12345"}, err: "wait 60 seconds", calls: map[string]int{sendCode: 1, signIn: 1}},
		{name: "number flood", prepare: fail(sendCode, rpc(400, "PHONE_NUMBER_FLOOD")), err: "wait a day", calls: map[string]int{sendCode: 1}},
		{name: "password flood", prepare: fail(sendCode, rpc(406, "PHONE_PASSWORD_FLOOD")), err: "wait a day", calls: map[string]int{sendCode: 1}},
		{name: "banned", prepare: fail(sendCode, rpc(400, "PHONE_NUMBER_BANNED")), err: "banned", calls: map[string]int{sendCode: 1}},
		{name: "wrong API id", prepare: fail(sendCode, rpc(400, "API_ID_INVALID")), err: "my.telegram.org", calls: map[string]int{sendCode: 1}},
		{name: "public API id", prepare: fail(sendCode, rpc(400, "API_ID_PUBLISHED_FLOOD")), err: "Create your own", calls: map[string]int{sendCode: 1}},
		{name: "no account", person: func(f *fake, p *faketg.Person) { p.SignUp = true }, answers: []any{"12345"}, err: "never creates one", calls: map[string]int{signIn: 1}},
		{name: "no account, old error", prepare: fail(signIn, rpc(400, "PHONE_NUMBER_UNOCCUPIED")), answers: []any{"12345"}, err: "never creates one"},
		{
			name: "new email address", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeSetUpEmailRequired{}, nil, 0)}
			}, prepare: fail("account.sendVerifyEmailCode", rpc(400, "EMAIL_NOT_ALLOWED")),
			answers: []any{"nonsense", "a@bad.example", "a@example.com", "111111", "654321", "12345"},
			says:    []string{"changes your account", "does not accept this address", "a***@example.com", "wrong or too old", "Open Telegram"},
			calls:   map[string]int{"account.sendVerifyEmailCode": 2, "account.verifyEmail": 2, signIn: 1},
		},
		{
			name: "code by email", person: func(f *fake, p *faketg.Person) {
				p.Code = "424242"
				p.Sent = []tg.AuthSentCodeClass{sentBy(emailCode, nil, 0)}
			},
			answers: []any{"111111", "424242"}, says: []string{"a***@example.com", "wrong or too old"}, calls: map[string]int{"auth.resetLoginEmail": 0, signIn: 2},
		},
		{
			name: "email cannot be read", person: func(f *fake, p *faketg.Person) { p.Sent = []tg.AuthSentCodeClass{sentBy(emailCode, nil, 0), inApp()} },
			answers: []any{"reset", "no", "reset", "yes", "12345"}, says: []string{"remove the email address", "Open Telegram"}, calls: map[string]int{"auth.resetLoginEmail": 1},
		},
		{
			name: "email is being removed", person: func(f *fake, p *faketg.Person) { p.Sent = []tg.AuthSentCodeClass{sentBy(pendingReset, nil, 0)} },
			answers: []any{io.EOF}, says: []string{"will be removed", "3 days"}, err: "EOF",
		},
		{
			name: "payment", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{&tg.AuthSentCodePaymentRequired{PhoneCodeHash: codeHash}}
			}, err: "payment", calls: map[string]int{sendCode: 1},
		},
		{
			name: "only for official apps", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeFirebaseSMS{Length: 5}, nil, 0)}
			}, err: "official app", calls: map[string]int{sendCode: 1, "auth.resendCode": 0},
		},
		{
			name: "official apps first", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeFirebaseSMS{Length: 5}, &tg.AuthCodeTypeSMS{}, 1), sentBy(&tg.AuthSentCodeTypeSMS{Length: 5}, nil, 0)}
			}, answers: []any{"12345"}, says: []string{"Asking for another one", "by SMS"}, calls: map[string]int{sendCode: 1, "auth.resendCode": 1},
		},
		{name: "other data centre", person: func(f *fake, p *faketg.Person) { p.Home = 4 }, answers: []any{"12345"}},
		{name: "other data centre with password", person: func(f *fake, p *faketg.Person) { p.Home = 1; f.SetPassword(p, "hunter2", "") }, answers: []any{"12345", "hunter2"}},
		// The connection breaks before each answer. gotd would repeat the request.
		{name: "no answer to the number", prepare: fail(sendCode, broken, broken, broken), err: "not repeated", calls: map[string]int{sendCode: 1, signIn: 0}},
		{
			name: "no answer to resend", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeApp{Length: 5}, &tg.AuthCodeTypeSMS{}, 0)}
			}, prepare: fail("auth.resendCode", broken, broken, broken), answers: []any{"resend"}, err: "not repeated", calls: map[string]int{sendCode: 1, "auth.resendCode": 1},
		},
		{name: "no answer to the code", prepare: fail(signIn, broken, broken, broken), answers: []any{"12345"}, err: "not repeated", calls: map[string]int{sendCode: 1, signIn: 1, "auth.logOut": 1}},
		{
			name: "no answer to the password", person: func(f *fake, p *faketg.Person) { f.SetPassword(p, "hunter2", "") },
			prepare: fail(password, broken, broken, broken), answers: []any{"12345", "hunter2"}, err: "not repeated", calls: map[string]int{password: 1, "auth.logOut": 1},
		},
		{
			name: "no answer to the email code", person: func(f *fake, p *faketg.Person) {
				p.Sent = []tg.AuthSentCodeClass{sentBy(&tg.AuthSentCodeTypeSetUpEmailRequired{}, nil, 0)}
			}, prepare: fail("account.verifyEmail", broken, broken, broken), answers: []any{"a@example.com", "654321"}, err: "not repeated", calls: map[string]int{"account.verifyEmail": 1},
		},
		{name: "cancelled", answers: []any{context.Canceled}, err: "canceled", calls: map[string]int{sendCode: 1, signIn: 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			p := f.Add("12025550100", 1000)
			if c.person != nil {
				c.person(f, p)
			}
			if c.prepare != nil {
				c.prepare(f)
			}
			s := openStore(t, t.TempDir())
			said := &bytes.Buffer{}
			answers := append([]any{"hello", "+1 (202) 555-0100"}, c.answers...)
			id, err := f.login(s, script(t, said, answers...))
			list, listErr := s.Sessions(context.Background())
			if listErr != nil {
				t.Fatal(listErr)
			}
			if c.err == "" {
				if err != nil {
					t.Fatalf("%v\n%s", err, said)
				}
				if id != 1000 || len(list) != 1 || list[0].Account != 1000 || list[0].APIID != 11 || list[0].APIHash != apiHash || len(f.Telegram.Logins) != 1 {
					t.Errorf("account %d, stored %d, devices at Telegram %d", id, len(list), len(f.Telegram.Logins))
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("error %v instead of %q", err, c.err)
				}
				if len(list) != 0 || len(f.Telegram.Logins) != 0 {
					t.Errorf("a failed login left something: stored %d, devices at Telegram %d", len(list), len(f.Telegram.Logins))
				}
			}
			rest := said.String()
			for _, want := range c.says {
				_, after, ok := strings.Cut(rest, want)
				if !ok {
					t.Errorf("%q is missing after the texts before it:\n%s", want, said)
					break
				}
				rest = after
			}
			for method, n := range c.calls {
				if got := f.Count(method); got != n {
					t.Errorf("%d calls of %s instead of %d", got, method, n)
				}
			}
			text := said.String()
			if err != nil {
				text += err.Error()
			}
			for _, secret := range []string{apiHash, "hunter2", codeHash} {
				if strings.Contains(text, secret) {
					t.Errorf("the output contains %q", secret)
				}
			}
			for line := range strings.Lines(said.String()) {
				if strings.HasPrefix(line, "ASK") && strings.Contains(line, "password") != strings.Contains(line, "true") {
					t.Errorf("only the password must be hidden: %s", line)
				}
			}
		})
	}
}

func TestLoginWrongNumber(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.Add("12025550100", 1000)
	s := openStore(t, t.TempDir())
	said := &bytes.Buffer{}
	if _, err := f.login(s, script(t, said, "+998 90 000 00 00", "+1 202 555 0100", "12345")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said.String(), "Check the country code") || f.Count("auth.sendCode") != 2 {
		t.Error(said)
	}
}

// gotd may store its data only after the login has finished.
func TestLoginDataComesLate(t *testing.T) {
	s := openStore(t, t.TempDir())
	data := &session.StorageMemory{}
	time.AfterFunc(300*time.Millisecond, func() { data.StoreSession(bg, []byte("late")) })
	if err := keepLogin(bg, s, LoginOptions{}, &tg.User{ID: 1000}, data); err != nil {
		t.Fatal(err)
	}
	if list, err := s.Sessions(bg); err != nil || len(list) != 1 || string(list[0].Data) != "late" {
		t.Error(list, err)
	}
}

// A login that cannot be stored must not stay in the user's list of devices.
func TestLoginNotStored(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.Add("12025550100", 1000)
	s := openStore(t, t.TempDir())
	_, err := f.login(s, script(t, io.Discard, "+12025550100", func() { s.Close() }, "12345"))
	if err == nil || !strings.Contains(err.Error(), "could not be stored") {
		t.Error(err)
	}
	if f.Count("auth.logOut") != 1 || len(f.Telegram.Logins) != 0 {
		t.Error("the login was not ended")
	}

	// The same, but Telegram cannot be reached any more either.
	s = openStore(t, t.TempDir())
	f.FailNext("auth.logOut", rpc(500, "INTERNAL"))
	_, err = f.login(s, script(t, io.Discard, "+12025550100", func() { s.Close() }, "12345"))
	if err == nil || !strings.Contains(err.Error(), "Devices") {
		t.Error("the user does not learn what is left to do: ", err)
	}
}

// Ctrl+C at any moment: the login is stored, or Telegram does not list it.
func TestLoginInterrupted(t *testing.T) {
	for _, c := range []struct {
		method string
		stored bool
	}{{"auth.sendCode", false}, {"auth.signIn", true}, {"account.getPassword", false}, {"auth.checkPassword", true}} {
		t.Run(c.method, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			p := f.Add("12025550100", 1000)
			if strings.Contains(strings.ToLower(c.method), "password") {
				f.SetPassword(p, "hunter2", "")
			}
			s := openStore(t, t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hold := make(chan struct{})
			f.Hold[c.method] = hold
			f.Before = func(method string) {
				if method == c.method {
					cancel()
					time.AfterFunc(300*time.Millisecond, func() { close(hold) })
				}
			}
			_, err := Login(ctx, s, LoginOptions{APIID: 11, APIHash: apiHash, Telegram: f.Options}, script(t, io.Discard, "+12025550100", "12345", "hunter2"))
			list, _ := s.Sessions(context.Background())
			f.Mu.Lock()
			defer f.Mu.Unlock()
			if (err == nil) != c.stored || (len(list) == 1) != c.stored || (len(f.Telegram.Logins) == 1) != c.stored {
				t.Errorf("error %v, stored %d, devices at Telegram %d", err, len(list), len(f.Telegram.Logins))
			}
		})
	}
}

// The answer to the code never arrives, but Telegram has accepted it.
func TestLoginWithoutAnswer(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.Add("12025550100", 1000)
	s := openStore(t, t.TempDir())
	calls := &loginCalls{}
	lost := telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error { return context.DeadlineExceeded })
	calls.Handle(lost)(context.Background(), &tg.AuthSignInRequest{}, nil)
	if !calls.unsure.Load() {
		t.Error("the lost answer was not noticed")
	}
	refused := telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error { return rpc(400, "PHONE_CODE_INVALID") })
	calls.Handle(refused)(context.Background(), &tg.AuthSignInRequest{}, nil)
	if calls.unsure.Load() {
		t.Error("a refusal creates no login")
	}

	never := make(chan struct{})
	defer close(never)
	f.Hold["auth.signIn"] = never
	begin := time.Now()
	_, err := f.loginWithin(65*time.Second, s, script(t, io.Discard, "+12025550100", "12345"))
	if err == nil || f.Count("auth.logOut") != 1 {
		t.Errorf("after %v: error %v, %d calls of auth.logOut", time.Since(begin), err, f.Count("auth.logOut"))
	}
}

// The API id is already refused while the connection is set up.
func TestLoginRefusedConnection(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.Cluster.Common().HandleFunc(tg.HelpGetConfigRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		return server.SendErr(req, tgerr.New(400, "API_ID_INVALID"))
	})
	_, err := f.login(openStore(t, t.TempDir()), script(t, io.Discard, "+12025550100"))
	if err == nil || !strings.Contains(err.Error(), "my.telegram.org") {
		t.Error(err)
	}
}

func TestLoginTwice(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.Add("12025550100", 1000)
	s := openStore(t, t.TempDir())
	f.mustLogin(s, "12025550100")
	first, _ := s.Sessions(context.Background())
	_, err := f.login(s, script(t, io.Discard, "+12025550100", "12345"))
	if err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Error(err)
	}
	list, _ := s.Sessions(context.Background())
	if len(list) != 1 || list[0].ID != first[0].ID || len(f.Telegram.Logins) != 1 {
		t.Errorf("stored %d, devices at Telegram %d", len(list), len(f.Telegram.Logins))
	}

	// After a lost login, a new one replaces it.
	if err := s.Update(context.Background(), func(t *store.Tx) error { return t.EndSession(first[0].ID, "") }); err != nil {
		t.Fatal(err)
	}
	f.mustLogin(s, "12025550100")
	if list, _ = s.Sessions(context.Background()); len(list) != 1 || list[0].ID == first[0].ID {
		t.Error("the new login is missing")
	}
}

func TestExplain(t *testing.T) {
	plain := errors.New("no network")
	if explain(plain) != plain {
		t.Error("an unknown error lost its text")
	}
}
