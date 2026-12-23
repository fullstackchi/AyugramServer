//go:build windows || linux

package recorder_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ayugram-server/app"
	"ayugram-server/faketg"
	"ayugram-server/recorder"
	"ayugram-server/store"
	"ayugram-server/wire"
)

// These tests run the whole program as a separate process in a real terminal,
// with a person at the keyboard. Only its Telegram is a fake.

const (
	fakeVariable = "AYUGRAM_TEST_TELEGRAM"
	phone        = "12025550100"
	password     = "hunter2 is long"
)

func TestMain(m *testing.M) {
	if text := os.Getenv(fakeVariable); text != "" { // we are the program
		options, err := faketg.Reach(text)
		if err != nil {
			panic(err)
		}
		os.Exit(app.Main(os.Args[1:], options))
	}
	os.Exit(m.Run())
}

type server struct {
	t   testing.TB
	f   *recorder.Fake
	dir string
}

func newServer(t testing.TB) *server {
	s := &server{t, recorder.NewFake(t), t.TempDir()}
	s.f.Join(phone, 1000, password)
	return s
}

func (s *server) env() []string {
	return append(os.Environ(), fakeVariable+"="+s.f.Address(), "AYUGRAM_DATA="+s.dir, "AYUGRAM_LISTEN=127.0.0.1:0")
}

// window is a terminal with the running program.
type window struct {
	t    testing.TB
	in   io.Writer
	p    *os.Process
	exit chan int

	mu     sync.Mutex
	raw    []byte
	passed int // what expect has already found
}

func (s *server) open(args ...string) *window {
	if len(args) == 0 || args[0] != "login" {
		s.f.Restart()
	}
	in, out, p, finish := startInTerminal(s.t, args, s.env())
	w := &window{t: s.t, in: in, p: p, exit: make(chan int, 1)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		b := make([]byte, 4096)
		for {
			n, err := out.Read(b)
			w.mu.Lock()
			w.raw = append(w.raw, b[:n]...)
			w.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	go func() {
		state, err := p.Wait()
		finish()
		<-read
		if err != nil {
			w.exit <- -1
			return
		}
		w.exit <- state.ExitCode()
	}()
	s.t.Cleanup(func() {
		p.Kill()
		select {
		case <-w.exit:
		case <-time.After(10 * time.Second):
		}
		if s.t.Failed() {
			s.t.Logf("screen of %q:\n%s", args, w.screen())
		}
		// Neither the screen nor the log may show a secret.
		for _, secret := range []string{recorder.FakeAPIHash, password} {
			if strings.Contains(w.screen(), secret) {
				s.t.Errorf("the terminal shows %q", secret)
			}
		}
	})
	return w
}

var (
	forward = regexp.MustCompile(`\x1b\[(\d*)C`)
	newLine = regexp.MustCompile(`\x1b\[\d*(;\d*)?H`)
	control = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\r`)
)

func (w *window) screen() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := forward.ReplaceAllStringFunc(string(w.raw), func(s string) string {
		n, _ := strconv.Atoi(forward.FindStringSubmatch(s)[1])
		return strings.Repeat(" ", max(n, 1))
	})
	return control.ReplaceAllString(newLine.ReplaceAllString(text, "\n"), "")
}

// expect waits until the text appears after everything that was expected
// before.
func (w *window) expect(text string) {
	w.t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		screen := w.screen()
		if i := strings.Index(screen[min(w.passed, len(screen)):], text); i >= 0 {
			w.passed += i + len(text)
			return
		}
	}
	w.t.Fatalf("%q does not appear", text)
}

func (w *window) keys(s string) {
	w.t.Helper()
	if _, err := io.WriteString(w.in, s); err != nil {
		w.t.Fatal(err)
	}
}

func (w *window) answer(question, text string) {
	w.t.Helper()
	w.expect(question)
	w.keys(text + "\r")
}

const ctrlC = "\x03"

func (w *window) ends(code int) {
	w.t.Helper()
	select {
	case got := <-w.exit:
		w.exit <- got
		if got != code {
			w.t.Fatalf("exit code %d instead of %d", got, code)
		}
	case <-time.After(40 * time.Second):
		w.t.Fatal("the program does not end")
	}
}

var linkText = regexp.MustCompile(`ayusrv1://\S+`)

func (w *window) link() wire.Link {
	w.t.Helper()
	w.expect("ayusrv1://")
	w.expect("allow TCP port")
	l, err := wire.ParseLink(linkText.FindString(w.screen()))
	if err != nil {
		w.t.Fatal(err)
	}
	return l
}

// steps is the whole first dialogue.
var steps = []struct{ question, answer string }{
	{"API id: ", "11"},
	{"API hash", recorder.FakeAPIHash},
	{"Phone number", "+1 202 555 0100"},
	{"Code: ", "12345"},
	{"Two-step verification password (hint: a pet): ", password},
	{"Address of this server", "127.0.0.1"},
}

// With systemd, the next command follows the first start at once.
func TestCommandsWaitForTheFirstStart(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	type result struct {
		out string
		err error
	}
	results := make(chan result)
	commands := [][]string{{"status"}, {"devices"}, {"link", "-address", "192.0.2.1", "-name", "Laptop"}}
	for _, args := range commands {
		go func() {
			out, err := s.command(args...)
			results <- result{out, err}
		}()
	}
	time.Sleep(time.Second)
	s.service()
	w := s.open("login")
	w.expect(steps[0].question)
	for range commands {
		if r := <-results; r.err != nil {
			t.Error(r.err, r.out)
		}
	}
}

// command runs the program without a terminal, as a script does.
func (s *server) command(args ...string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, self, args...)
	c.Env = s.env()
	out, err := c.CombinedOutput()
	return string(out), err
}

// ask makes a request as AyuGram does it. The certificate must be the one of
// the link.
func ask(l wire.Link, path string) (int, string, error) {
	client := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(c tls.ConnectionState) error {
			if sha256.Sum256(c.PeerCertificates[0].Raw) != l.Pin {
				return errors.New("another certificate")
			}
			return nil
		},
	}}}
	r, err := http.NewRequest("GET", fmt.Sprintf("https://127.0.0.1:%d%s", l.Port, path), nil)
	if err != nil {
		return 0, "", err
	}
	r.Header.Set("Authorization", "Bearer "+linkToken(l))
	a, err := client.Do(r)
	if err != nil {
		return 0, "", err
	}
	defer a.Body.Close()
	b, err := io.ReadAll(a.Body)
	return a.StatusCode, string(b), err
}

func linkToken(l wire.Link) string {
	s := l.String()
	return s[strings.LastIndex(s, "/")+1:]
}

func (s *server) eventually(what string, ok func() bool) {
	s.t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	s.t.Fatalf("this never happened: %s", what)
}

// records checks that the program saves a deleted message.
func (s *server) records(id int) {
	s.t.Helper()
	s.eventually("online", func() bool { return s.f.Online(1000) })
	s.f.Message(phone, id, "a message")
	s.f.Message(phone, id, "")
	s.saved(id)
}

func (s *server) saved(count int) {
	s.t.Helper()
	s.eventually("the message is saved", func() bool {
		out, err := s.command("status")
		if err != nil {
			s.t.Fatal(out)
		}
		return strings.Contains(out, fmt.Sprintf("Deleted and edited messages saved: %d\n", count))
	})
}

func TestFirstRun(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	w := s.open()
	w.expect("Welcome to ayugram-server")
	w.answer("API id: ", recorder.FakeAPIHash[:31]+"1") // the wrong one of the two
	w.answer("The API id comes first", "")
	w.answer("The API id is a number", "12")
	w.answer("API hash", "0123")
	w.answer("This was 4 characters long", " "+strings.ToUpper(recorder.FakeAPIHash)+" ")
	w.answer("Phone number", "none")
	w.answer("A number has 7 to 15 digits", "+1 (202) 555-0100")
	w.expect("Telegram does not accept the API id and hash")
	w.answer("API id: ", "11")
	w.answer("API hash", recorder.FakeAPIHash)
	w.answer("Phone number", "+44 20 7946 0000")
	w.answer("Telegram does not know this number format", "+1 202 555 0100")
	w.expect("Never send this code to anybody")
	w.answer("Code: ", "1234")
	w.answer("The code has 5 digits", "54321")
	w.answer("This code is wrong", "1 23-45")
	w.answer("password (hint: a pet): ", "wrong")
	w.answer("This password is wrong", password)
	w.expect("Connected: Person 1000 (1000)")
	w.answer("Address of this server", "not an address")
	s.records(1) // before the last question is answered
	w.answer("This does not work", "127.0.0.1")
	l := w.link()
	w.expect("The next start asks nothing")
	if n := s.f.Logins(); n != 1 {
		t.Error(n, "logins")
	}
	if status, body, err := ask(l, "/v1/server"); status != 200 || !strings.Contains(body, `"user_id":"1000"`) && !strings.Contains(body, `"user_id":1000`) {
		t.Error(status, body, err)
	}
	w.keys(ctrlC)
	w.expect("ayugram-server has stopped")
	w.ends(0)

	// The next start asks nothing, and the link still works.
	w = s.open("-listen", fmt.Sprint("127.0.0.1:", l.Port))
	w.expect("ayugram-server is running")
	s.records(2)
	if status, body, err := ask(l, "/v1/server"); status != 200 {
		t.Error(status, body, err)
	}
	if n := s.f.Logins(); n != 1 {
		t.Error(n, "logins")
	}
	w.keys(ctrlC)
	w.ends(0)
	for _, question := range steps {
		if strings.Contains(w.screen(), question.question) {
			t.Error("asked again:", question.question)
		}
	}
}

// Ctrl+C at every question leaves nothing behind, neither here nor at Telegram.
// The next start works.
func TestStopAtEveryQuestion(t *testing.T) {
	t.Parallel()
	for stop, at := range steps {
		t.Run(strings.Fields(at.question)[0]+strconv.Itoa(stop), func(t *testing.T) {
			t.Parallel()
			s := newServer(t)
			w := s.open()
			for _, step := range steps[:stop] {
				w.answer(step.question, step.answer)
			}
			w.expect(at.question)
			w.keys("12") // also in the middle of an answer
			w.keys(ctrlC)
			w.expect("Stopped.")
			w.ends(1)

			db, err := store.Open(s.dir)
			if err != nil {
				t.Fatal(err)
			}
			accounts, err := db.Accounts(context.Background())
			devices, err2 := db.Devices(context.Background())
			if err := errors.Join(err, err2, db.Close()); err != nil {
				t.Fatal(err)
			}
			complete := 0 // the last question comes after the login
			if stop == len(steps)-1 {
				complete = 1
			}
			if len(accounts) != complete || s.f.Logins() != complete || len(devices) != 0 {
				t.Errorf("%d accounts, %d logins, %d devices", len(accounts), s.f.Logins(), len(devices))
			}

			w = s.open()
			for _, step := range steps[complete*stop:] {
				w.answer(step.question, step.answer)
			}
			w.link()
			s.records(1)
			if s.f.Logins() != 1 {
				t.Error(s.f.Logins(), "logins")
			}
		})
	}
}

// service runs the program without a terminal, as systemd and Docker do.
func (s *server) service(args ...string) (log *output, p *os.Process, wait func() error) {
	self, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	c := exec.Command(self, args...)
	s.f.Restart()
	log = &output{}
	c.Env, c.Stdout, c.Stderr = s.env(), log, log
	if err := c.Start(); err != nil {
		s.t.Fatal(err)
	}
	wait = sync.OnceValue(c.Wait)
	s.t.Cleanup(func() {
		c.Process.Kill()
		wait()
		if s.t.Failed() {
			s.t.Log("log of the service:\n" + log.String())
		}
	})
	return log, c.Process, wait
}

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// The service runs without a terminal, and all commands work next to it.
func TestService(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	run := func(wantOK bool, want string, args ...string) string {
		t.Helper()
		out, err := s.command(args...)
		if (err == nil) != wantOK || !strings.Contains(out, want) {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
		return out
	}
	run(false, "there is no data in", "status")
	log, p, wait := s.service() // no command and no terminal
	s.eventually("a hint", func() bool { return strings.Contains(log.String(), "Open a terminal and run: ayugram-server login") })
	run(true, "No Telegram account is connected", "status")
	run(false, "a login needs a terminal", "login")
	run(false, "in use by another ayugram-server", "run")

	w := s.open("login")
	for _, step := range steps {
		w.answer(step.question, step.answer)
	}
	first := w.link()
	w.expect("The running service uses the account within a few seconds.")
	w.ends(0)
	s.records(1)
	run(true, "Service: running", "status")
	s.eventually("the last sign of life", func() bool {
		out, _ := s.command("status")
		return strings.Contains(out, "Last sign of life: "+time.Now().Format("2006-01-02"))
	})
	run(true, "(all of them are kept)", "status")

	// A second device, and its end.
	out := run(true, "ayusrv1://", "link", "-address", "[::1]", "-name", "Laptop")
	second, err := wire.ParseLink(linkText.FindString(out))
	if err != nil || second.Port != first.Port || second.Pin != first.Pin {
		t.Fatal(second.Port, err)
	}
	if status, _, err := ask(second, "/v1/server"); status != 200 {
		t.Fatal(status, err)
	}
	run(true, "2  Laptop", "devices")
	run(true, "no longer works", "revoke", "2")
	run(false, "there is no device 2", "revoke", "2")
	s.eventually("the revoked link is refused", func() bool { status, _, _ := ask(second, "/v1/server"); return status == 401 })
	if status, _, err := ask(first, "/v1/server"); status != 200 {
		t.Fatal(status, err)
	}

	s.f.Freeze(phone)
	s.eventually("the account is frozen", func() bool {
		out, _ := s.command("status")
		return strings.Contains(out, "State: FROZEN. Telegram has frozen this account since 2023-11-14.")
	})

	// Killed in the middle of work, with news while it is down.
	s.f.Message(phone, 2, "before the end")
	time.Sleep(time.Second)
	p.Kill()
	wait()
	run(true, "Service: NOT RUNNING", "status")
	s.f.Message(phone, 2, "")
	log, p, wait = s.service("run")
	s.saved(2)

	// The service ends the login by itself.
	run(false, "the account 5 is not connected", "logout", "5")
	run(true, "Logged out.", "logout", "1000")
	if n := s.f.Logins(); n != 0 {
		t.Error(n, "logins")
	}
	run(true, "LOGIN REQUIRED. You logged out.", "status")
	if status, body, _ := ask(first, "/v1/server"); status != 200 && status != 0 || strings.Contains(body, `"ok"`) {
		t.Error(status, body)
	}

	// A new login, with the same API id. The messages are still there.
	w = s.open("login")
	w.answer("API id (press Enter to use 11 again): ", "")
	for _, step := range steps[2:5] {
		w.answer(step.question, step.answer)
	}
	w.expect("The running service uses the account")
	w.ends(0)
	s.records(3)

	// Without the service, the command ends the login.
	p.Kill()
	wait()
	run(true, "Logged out.", "logout", "1000")
	if n := s.f.Logins(); n != 0 {
		t.Error(n, "logins")
	}
	for _, secret := range []string{recorder.FakeAPIHash, password, linkToken(first), linkToken(second)} {
		if strings.Contains(log.String(), secret) {
			t.Error("a secret is in the log")
		}
	}
}
