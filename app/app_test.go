package app

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"ayugram-server/httpapi"
	"ayugram-server/recorder"
	"ayugram-server/store"
	"ayugram-server/wire"
)

func TestSettings(t *testing.T) {
	t.Setenv("AYUGRAM_MAX_FILE", "1 gb")
	t.Setenv("AYUGRAM_KEEP_DAYS", "7")
	f := flag.NewFlagSet("", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	o := serviceFlags(f)
	if err := f.Parse([]string{"-keep-days", "8", "-min-free", "100", "-listen", "127.0.0.1:1"}); err != nil || o.bad != nil {
		t.Fatal(err, o.bad)
	}
	want := recorder.DefaultLimits()
	want.File, want.Keep, want.MinFree = 1<<30, want.Keep/30*8, 100
	if o.limits != want || o.listen != "127.0.0.1:1" {
		t.Errorf("%+v", o)
	}
	for _, bad := range []string{"", "-1", "1.5GB", "10XB", "99999999TB", "MB"} {
		if err := (size{new(int64)}).Set(bad); err == nil {
			t.Errorf("the size %q was accepted", bad)
		}
	}
	t.Setenv("AYUGRAM_MAX_FILE", "big")
	if serviceFlags(flag.NewFlagSet("", flag.ContinueOnError)).bad == nil {
		t.Error("a wrong variable was accepted")
	}
}

func TestSplitAddress(t *testing.T) {
	for text, want := range map[string]string{
		"203.0.113.5": "203.0.113.5 8443", " example.org:9000 ": "example.org 9000", "2001:db8::1": "2001:db8::1 8443",
		"[2001:db8::1]": "2001:db8::1 8443", "[2001:db8::1]:9000": "2001:db8::1 9000",
	} {
		host, port, err := splitAddress(text, 8443)
		if got := host + " " + strconv.Itoa(port); err != nil || got != want {
			t.Errorf("%q: %q %v", text, got, err)
		}
	}
	for _, bad := range []string{"example.org:0", "example.org:x", "example.org:70000"} {
		if _, _, err := splitAddress(bad, 8443); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// Two commands at the very first start must agree on one certificate, because
// the links contain its fingerprint. The second one waits for the first.
func TestCertificateRace(t *testing.T) {
	dir := t.TempDir()
	first, second := &app{}, &app{}
	for _, a := range []*app{first, second} {
		if err := a.open(t.Context(), dir, true); err != nil {
			t.Fatal(err)
		}
		defer a.store.Close()
	}
	type result struct {
		pin [32]byte
		err error
	}
	done := make(chan result, 1)
	var pin [32]byte
	if err := first.store.Update(context.Background(), func(*store.Tx) (err error) {
		go func() {
			_, pin, err := second.certificate(context.Background())
			done <- result{pin, err}
		}()
		time.Sleep(300 * time.Millisecond)
		if len(done) > 0 {
			t.Error("the second command does not wait")
		}
		_, pin, err = httpapi.Certificate(dir)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.pin != pin {
		t.Error("another certificate, or", r.err)
	}
}

// status and login hold the lock for a moment. A service that starts then must
// not give up.
func TestLockForAMoment(t *testing.T) {
	a := &app{}
	if err := a.open(t.Context(), t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	defer a.store.Close()
	unlock, err := a.store.Lock()
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(500*time.Millisecond, func() { unlock() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.serve(ctx, &serviceOptions{limits: recorder.DefaultLimits(), listen: "127.0.0.1:0"}, false); err != nil {
		t.Error(err)
	}
}

// Another program holds the database. The user learns why nothing happens, and
// Ctrl+C ends the waiting at once.
func TestOpenWaits(t *testing.T) {
	dir := t.TempDir()
	defer func() { // the abandoned opening ends after this test has let go
		for end := time.Now().Add(20 * time.Second); os.RemoveAll(dir) != nil && time.Now().Before(end); {
			time.Sleep(50 * time.Millisecond)
		}
	}()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer out.Close()
	stderr := os.Stderr
	os.Stderr = out
	defer func() { os.Stderr = stderr }()
	if err := s.Update(t.Context(), func(*store.Tx) error {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			line := make([]byte, 100)
			n, _ := in.Read(line)
			if !strings.HasPrefix(string(line[:n]), "Waiting for the database") {
				t.Errorf("%q", line[:n])
			}
			cancel()
		}()
		begin := time.Now()
		a := &app{}
		if err := a.open(ctx, dir, false); !errors.Is(err, context.Canceled) || a.store != nil {
			t.Error(err)
		}
		if d := time.Since(begin); d < openSlow || d > openSlow+5*time.Second {
			t.Errorf("ended after %v", d)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Viewers of stories are not counted as messages.
func TestStatusOfStories(t *testing.T) {
	var out strings.Builder
	a := &app{out: &out}
	if err := a.open(t.Context(), t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	defer a.store.Close()
	if err := a.store.Update(t.Context(), func(tx *store.Tx) error {
		err := errors.Join(tx.PutAccount(1000, "Me", store.StateOK),
			tx.AddStory(1000, store.Story{ID: 7, Posted: 1, Expires: 100, Next: 50}), tx.AddStory(1000, store.Story{ID: 8, Posted: 1, Expires: 100, Next: 50}))
		for user := range int64(3) {
			_, e := tx.SaveViewers(1000, 7, []wire.Viewer{{User: wire.Peer{Type: wire.User, ID: 5 + user}, Date: 9}})
			err = errors.Join(err, e)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.status(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Deleted and edited messages saved: 0\n", "Your stories with saved viewers: 1 (3 viewers), still being watched: 2\n"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("%q is missing in\n%s", line, out.String())
		}
	}
}
