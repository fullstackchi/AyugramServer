package recorder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"ayugram-server/store"
	"ayugram-server/wire"
)

// quietAccount is one to which nothing happens at all.
func quietAccount(t *testing.T, dir string) *store.Store {
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(bg, func(t *store.Tx) error {
		return errors.Join(t.PutAccount(1000, "", store.StateOK), t.PutUpdateState(1000, store.UpdateState{Pts: 1, Date: 1, Seq: 1}))
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// The watchdog leaves a quiet account alone. gotd itself asks for the news
// every 15 minutes, and nothing comes on top of that. While Telegram demands
// silence for hours, there is no alarm either.
func TestQuietAccount(t *testing.T) {
	for _, demanded := range []bool{false, true} {
		dir := t.TempDir()
		t.Run(fmt.Sprint("demanded silence ", demanded), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := quietAccount(t, dir)
				defer s.Close()
				asked := 0
				run := follow(t, s, func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
					if asked++; demanded && asked == 2 {
						return rpc(420, "FLOOD_WAIT_21600")
					}
					out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifferenceEmpty{Date: 1, Seq: 1}
					return nil
				})
				defer run.stop()
				time.Sleep(48 * time.Hour)
				synctest.Wait()
				if most := 48*4 + 1; asked > most || !demanded && asked < most-3 {
					t.Errorf("asked %d times in two days", asked)
				}
				if since := time.Since(time.Unix(run.alive.Load(), 0)); since > 20*time.Minute {
					t.Errorf("the last sign of life was %v ago", since)
				}
			})
		})
	}
}

// The main loop hangs, for a reason that nobody knows. The log must show where,
// and the account must be recorded again.
func TestWatchdog(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, func(v *Service) {
		v.timing.silent = 4 * time.Second
		v.exit = func() { t.Error("the program ends") }
	})
	ready(t, f, s, 1000)
	position := func() int { v, _, _ := s.UpdateState(bg, 1000); return v.Pts }
	before := position()
	hold := make(chan struct{})
	defer close(hold)
	f.Mu.Lock()
	f.Hold = map[string]chan struct{}{"updates.getDifference": hold}
	f.Push(p, &tg.UpdatePtsChanged{})
	f.Mu.Unlock()
	eventually(t, "the alarm", func() bool { return strings.Contains(r.logs.String(), "the connection hangs") })
	f.Mu.Lock()
	f.Hold = nil
	f.Mu.Unlock()
	f.Happen(p, 'n', 1, fromAlice(1, "after the alarm"))
	known(t, s, 1000, withAlice, 1, "after the alarm")
	eventually(t, "a new main loop", func() bool { return position() > before })
	if log := r.logs.String(); !strings.Contains(log, "internalState") || !strings.Contains(log, "goroutines=") {
		t.Error("the log does not show where the main loop hangs")
	}
}

// watched runs only the watchdog, with artificial time.
func watched(t *testing.T, connected int64) (a *account, c *calls, cancelled *atomic.Bool, exits *atomic.Int32, ended chan struct{}, stop func()) {
	log, _ := newLog(t)
	cancelled, exits, ended = new(atomic.Bool), new(atomic.Int32), make(chan struct{})
	a = newAccount(&Service{Log: log, timing: timing{tick: time.Second, silent: silentLoop, hanging: hanging}, exit: func() { exits.Add(1) }}, store.Session{Account: 1000})
	a.connected.Store(connected)
	c = newCalls(&pacer{}, nil, 0)
	c.sign()
	ctx, stop := context.WithCancel(bg)
	go a.watch(ctx, func() { cancelled.Store(true) }, c, ended)
	return a, c, cancelled, exits, ended, stop
}

func TestWatchdogLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, c, cancelled, exits, ended, stop := watched(t, 0)
		defer stop()
		for range 200 { // no internet, so every attempt fails
			time.Sleep(hanging - time.Minute)
			a.attempts.Add(1)
		}
		if cancelled.Load() {
			t.Fatal("an alarm although there is no connection")
		}
		a.connected.Store(1)
		time.Sleep(silentLoop - time.Minute)
		c.sign()
		time.Sleep(silentLoop - time.Minute)
		if cancelled.Load() {
			t.Fatal("an alarm too early")
		}
		time.Sleep(2 * time.Minute)
		if !cancelled.Load() {
			t.Fatal("no alarm")
		}
		close(ended)
		time.Sleep(time.Hour)
		if exits.Load() != 0 {
			t.Error("the program ends although the connection has ended")
		}
	})
	// An attempt to connect that never ends.
	synctest.Test(t, func(t *testing.T) {
		_, _, cancelled, _, ended, stop := watched(t, 0)
		defer stop()
		defer close(ended)
		time.Sleep(hanging - time.Minute)
		if cancelled.Load() {
			t.Fatal("an alarm too early")
		}
		time.Sleep(2 * time.Minute)
		if !cancelled.Load() {
			t.Fatal("no alarm")
		}
	})
	// Something else ends the connection, and it hangs then.
	for _, hangs := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			_, _, _, exits, ended, stop := watched(t, 1)
			stop()
			if !hangs {
				close(ended)
			}
			time.Sleep(closing - time.Second)
			if exits.Load() != 0 {
				t.Fatal("the program ends too early")
			}
			time.Sleep(time.Minute)
			if (exits.Load() == 1) != hangs {
				t.Errorf("hangs: %v, ended %d times", hangs, exits.Load())
			}
		})
	}
	// The connection cannot be ended.
	synctest.Test(t, func(t *testing.T) {
		_, _, cancelled, exits, _, stop := watched(t, 1)
		defer stop()
		time.Sleep(silentLoop + time.Minute)
		if !cancelled.Load() || exits.Load() != 0 {
			t.Fatal(cancelled.Load(), exits.Load())
		}
		time.Sleep(closing)
		if exits.Load() != 1 {
			t.Error("the program does not end")
		}
	})
}

// The computer slept, or its clock was set.
func TestStep(t *testing.T) {
	for passed, want := range map[time.Duration]time.Duration{time.Second: time.Second, 8 * time.Hour: 2 * time.Second, -time.Hour: 0} {
		last := time.Now().Round(0).Add(-passed)
		if got := step(&last, 2*time.Second); (got - want).Abs() > 100*time.Millisecond {
			t.Errorf("%v counted as %v", passed, got)
		}
		if time.Since(last) > time.Second {
			t.Error("the next step begins at", last)
		}
	}
}

// Only connected time counts for an event that waits for its file, and only
// once.
func TestConnectedTime(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := quietAccount(t, dir)
		defer s.Close()
		m := wire.Message{Chat: withAlice, From: withAlice, ID: 1, Text: "a photo", Media: &wire.Media{Type: "photo", ID: 7, File: &wire.File{MimeType: "image/jpeg"}}}
		if err := s.Update(bg, func(t *store.Tx) error {
			return errors.Join(t.Save(1000, m, false, 1), t.AddSource(1000, store.Source{Media: "p7", Chat: withAlice, MsgID: 1, Size: 5, Location: []byte("x")}), t.Delete(1000, 0, []int{1}, 5))
		}); err != nil {
			t.Fatal(err)
		}
		log, _ := newLog(t)
		a := newAccount(&Service{Store: s, Log: log, timing: timing{tick: time.Second}}, store.Session{Account: 1000})
		p, err := a.pacer(bg, 1000)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(bg)
		done := make(chan struct{})
		go func() { a.timers(ctx, newCalls(p, nil, 0)); close(done) }()
		defer func() { cancel(); <-done }()
		for _, part := range []struct {
			connected int64
			time      time.Duration
			events    int
		}{{0, 10 * time.Hour, 0}, {1, 3 * time.Hour, 0}, {0, 10 * time.Hour, 0}, {1, 3*time.Hour - 5*time.Minute, 0}, {1, 10 * time.Minute, 1}} {
			a.connected.Store(part.connected)
			time.Sleep(part.time)
			if n := len(events(t, s, 1000)); n != part.events {
				t.Fatalf("%d events after %+v", n, part)
			}
		}
	})
}

// A lost answer must not block an account for ever.
func TestCallTimeout(t *testing.T) {
	s := openStore(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		c, _ := testCalls(t, s, 0)
		c.ask = func(context.Context, int64) {}
		for _, in := range []bin.Encoder{&tg.UpdatesGetStateRequest{}, &tg.UpdatesGetDifferenceRequest{}, &tg.UploadGetFileRequest{}} {
			begin := time.Now()
			err := c.Handle(telegram.InvokeFunc(never))(bg, in, &tg.UpdatesDifferenceBox{})
			if took := time.Since(begin); !errors.Is(err, context.DeadlineExceeded) || took != callTimeout {
				t.Errorf("%T ended after %v: %v", in, took, err)
			}
		}
	})
}

func never(ctx context.Context, _ bin.Encoder, _ bin.Decoder) error {
	<-ctx.Done()
	return ctx.Err()
}
