package recorder

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/transport"

	"ayugram-server/faketg"
	"ayugram-server/store"
	"ayugram-server/wire"
)

// These tests are about connections that break, hang or are refused.

// wires opens the connections of a server, and can break or refuse them.
type wires struct {
	mu     sync.Mutex
	open   []net.Conn
	dials  int
	refuse bool // with the error 429 of the transport
}

func (w *wires) resolver() dcs.Resolver {
	return dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate, Dial: w.dial})
}

func (w *wires) dial(ctx context.Context, network, address string) (net.Conn, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dials++
	if w.refuse {
		here, there := net.Pipe()
		go io.Copy(io.Discard, there)
		frame := binary.LittleEndian.AppendUint32(nil, 4)
		return refusedConn{here, bytes.NewReader(binary.LittleEndian.AppendUint32(frame, ^uint32(429-1)))}, nil
	}
	c, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err == nil {
		w.open = append(w.open, c)
	}
	return c, err
}

func (w *wires) cut() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.open {
		c.Close()
	}
	w.open = nil
}

func (w *wires) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dials
}

type refusedConn struct {
	net.Conn
	answer io.Reader
}

func (c refusedConn) Read(b []byte) (int, error) { return c.answer.Read(b) }

// Telegram accepts a connection, but never answers its first request. gotd
// would wait for ever.
func TestConnectionNeverReady(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	var silent, asked atomic.Int32
	f.Cluster.Common().HandleFunc(tg.HelpGetConfigRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		asked.Add(1)
		if silent.Add(-1) >= 0 {
			return nil
		}
		return server.SendResult(req, &tg.Config{ThisDC: req.DC, DCOptions: f.Cluster.List().Options})
	})
	w := &wires{}
	r := start(t, f, s, func(v *Service) {
		v.Telegram.Resolver = w.resolver()
		v.timing.hanging = 2 * time.Second
		v.exit = func() { t.Error("the program ends") }
	})
	ready(t, f, s, 1000)
	before := asked.Load()
	silent.Store(1)
	w.cut()
	eventually(t, "the request without an answer", func() bool { return asked.Load() > before })
	eventually(t, "a new connection", func() bool { return asked.Load() > before+1 })
	f.Happen(p, 'n', 1, fromAlice(1, "back again"))
	known(t, s, 1000, withAlice, 1, "back again")
	if !strings.Contains(r.logs.String(), "does not complete the connection") {
		t.Error("the log does not tell")
	}
}

// Telegram removes the timer of a message, but this update gets lost, and the
// news can only be fetched after a demanded wait. The message still exists.
func TestLostTimerChange(t *testing.T) {
	for _, channel := range []bool{false, true} {
		t.Run(map[bool]string{true: "channel", false: "private"}[channel], func(t *testing.T) {
			t.Parallel()
			f, p, s := setup(t)
			f.AddChannel(300, nil, p)
			f.mustLogin(s, phone)
			start(t, f, s, nil)
			ready(t, f, s, 1000)
			chat, method := withAlice, "updates.getDifference"
			change := func(kind byte, id int, m *tg.Message) { f.Happen(p, kind, id, m) }
			if channel {
				chat, method = wire.Peer{Type: wire.Channel, ID: 300}, channelDifference
				change = func(kind byte, id int, m *tg.Message) {
					m.PeerID = &tg.PeerChannel{ChannelID: 300}
					f.HappenIn(300, kind, id, m)
				}
			}
			change('n', 1, timedMessage(1, "first", 3))
			known(t, s, 1000, chat, 1, "first")
			time.Sleep(500 * time.Millisecond) // all news are stored now
			quiet := func(v bool) { f.Mu.Lock(); p.Quiet = v; f.Mu.Unlock() }
			quiet(true)
			change('e', 1, editedAt(fromAlice(1, ""), 3000, "stays"))
			quiet(false)
			f.FailNext(method, rpc(420, "FLOOD_WAIT_5"))
			change('n', 2, fromAlice(2, "next"))
			known(t, s, 1000, chat, 1, "stays")
			expectEvents(t, s, 1000, "edited "+map[bool]string{true: "c300", false: "u555"}[channel]+"#1 first\n")
		})
	}
}

// The connection breaks for a moment, and the update that removes a timer gets
// lost. Telegram continues the same session, so nothing says that news are
// missing.
func TestTimerAfterBrokenConnection(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	w := &wires{}
	start(t, f, s, func(v *Service) { v.Telegram.Resolver = w.resolver() })
	ready(t, f, s, 1000)
	f.Happen(p, 'n', 1, timedMessage(1, "first", 3))
	known(t, s, 1000, withAlice, 1, "first")
	time.Sleep(500 * time.Millisecond)
	f.Mu.Lock()
	p.Quiet = true
	f.Mu.Unlock()
	f.Happen(p, 'e', 1, editedAt(fromAlice(1, ""), 3000, "stays"))
	before := f.Count("users.getUsers")
	w.cut()
	eventually(t, "a new connection", func() bool { return f.Count("users.getUsers") > before })
	known(t, s, 1000, withAlice, 1, "stays")
	expectEvents(t, s, 1000, "edited u555#1 first\n")
}

// During a short break, messages are sent and deleted. Telegram repeats the
// updates before or after the server has asked for the news, and it may announce
// a new session. Nothing but these updates has the content.
func TestDeletedDuringBreak(t *testing.T) {
	t.Run("same session, soon", func(t *testing.T) { deletedDuringBreak(t, false, time.Second) })
	t.Run("same session, late", func(t *testing.T) { deletedDuringBreak(t, false, reconnectPause+2*time.Second) })
	t.Run("new session", func(t *testing.T) { deletedDuringBreak(t, true, time.Second) })
}

func deletedDuringBreak(t *testing.T, newSession bool, repeated time.Duration) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	w := &wires{}
	start(t, f, s, func(v *Service) { v.Telegram.Resolver = w.resolver() })
	ready(t, f, s, 1000)
	inThe := wire.Peer{Type: wire.Channel, ID: 300}
	f.Happen(p, 'n', 1, fromAlice(1, "before"))
	f.HappenIn(300, 'n', 1, inChannel(300, 1, "before"))
	known(t, s, 1000, withAlice, 1, "before")
	known(t, s, 1000, inThe, 1, "before")

	differences := f.Count("updates.getDifference")
	f.pause(p, w, func() {
		if newSession {
			f.Lose()
		}
		f.Happen(p, 'n', 2, fromAlice(2, "gone at once"))
		f.Happen(p, 'd', 2, nil)
		f.HappenIn(300, 'n', 2, inChannel(300, 2, "gone too"))
		f.HappenIn(300, 'd', 2, nil)
	})
	time.Sleep(repeated)
	if asked := f.Count("updates.getDifference") > differences; asked != (newSession || repeated > reconnectPause) {
		t.Error("asked for the news:", asked)
	}
	f.Mu.Lock()
	for _, u := range p.Missed {
		f.Push(p, u)
	}
	f.Mu.Unlock()
	eventually(t, "both deletions", func() bool { return len(events(t, s, 1000)) == 2 })
	var texts []string
	for _, e := range events(t, s, 1000) {
		texts = append(texts, e.Message.Text)
	}
	slices.Sort(texts)
	if !slices.Equal(texts, []string{"gone at once", "gone too"}) {
		t.Error(texts)
	}
}

// Telegram continues the same session, but repeats nothing.
func TestNothingRepeatedAfterBreak(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	w := &wires{}
	start(t, f, s, func(v *Service) { v.Telegram.Resolver = w.resolver() })
	ready(t, f, s, 1000)
	before := f.Count("updates.getDifference")
	f.pause(p, w, func() {
		f.Happen(p, 'n', 1, fromAlice(1, "in the break"))
		f.HappenIn(300, 'n', 1, inChannel(300, 1, "in the channel"))
	})
	known(t, s, 1000, withAlice, 1, "in the break")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 1, "in the channel")
	time.Sleep(time.Second)
	if n := f.Count("updates.getDifference") - before; n != 1 {
		t.Errorf("asked %d times", n)
	}
}

// pause breaks the connection, and nothing that happens in fn is pushed. It
// returns when the server is back. Telegram does not announce a new session.
func (f *fake) pause(p *faketg.Person, w *wires, fn func()) {
	f.t.Helper()
	f.Mu.Lock()
	p.Quiet = true
	f.Mu.Unlock()
	before := f.Count("users.getUsers")
	w.cut()
	fn()
	eventually(f.t, "a new connection", func() bool { return f.Count("users.getUsers") > before })
	f.Mu.Lock()
	p.Quiet = false
	f.Mu.Unlock()
}

// The connection breaks again and again.
func TestNewsAfterEachConnection(t *testing.T) {
	s := openStore(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		c, _ := testCalls(t, s, 0)
		var asked []time.Time
		fetch := c.Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error { return nil }))
		news := func() {
			if err := fetch(bg, &tg.UpdatesGetDifferenceRequest{}, nil); err != nil {
				t.Error(err)
			}
		}
		c.ask = func(context.Context, int64) { asked = append(asked, time.Now()); time.AfterFunc(time.Second, news) }
		connected := true
		reconnect := func() { c.reconnected(bg, func() bool { return connected }) }

		for range 100 {
			reconnect()
			time.Sleep(6 * time.Second)
		}
		reconnect()
		last := time.Now()
		pass := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		pass(time.Hour)
		if n := len(asked); n < 5 || n > 12 || !asked[n-1].After(last) || asked[n-1].Sub(last) > time.Minute {
			t.Errorf("asked %d times in ten minutes, the last connection was at %v: %v", n, last, asked)
		}
		for i := 1; i < len(asked); i++ {
			if asked[i].Sub(asked[i-1]) < time.Minute {
				t.Error("asked twice within a minute")
			}
		}

		n := len(asked)
		reconnect()
		pass(time.Second)
		news() // for another reason
		pass(time.Hour)
		connected = false
		reconnect()
		pass(time.Hour)
		if len(asked) != n {
			t.Error("asked without a need")
		}
		connected = true
		reconnect()
		pass(reconnectPause + time.Second)
		if len(asked) != n+1 {
			t.Error("not asked after a single break")
		}
	})
}

// A request for news fails once, and gotd forgets it.
func TestNewsAreAskedForAgain(t *testing.T) {
	s := openStore(t, t.TempDir())
	private := func() bin.Encoder { return &tg.UpdatesGetDifferenceRequest{} }
	channel := func() bin.Encoder {
		return &tg.UpdatesGetChannelDifferenceRequest{Channel: &tg.InputChannel{ChannelID: 300}}
	}
	for id, request := range map[int64]func() bin.Encoder{0: private, 300: channel} {
		synctest.Test(t, func(t *testing.T) {
			c, _ := testCalls(t, s, 0)
			var asked []int64
			c.ask = func(_ context.Context, channel int64) { asked = append(asked, channel) }
			answer := error(rpc(500, "INTERNAL"))
			call := c.Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error { return answer }))
			for range 3 { // gotd's own tries must not add up
				if call(bg, request(), nil) == nil {
					t.Fatal("no error")
				}
			}
			time.Sleep(90 * time.Second)
			synctest.Wait()
			if !slices.Equal(asked, []int64{id}) {
				t.Fatalf("%d: asked again for %v", id, asked)
			}
			call(bg, request(), nil)
			answer = nil
			time.Sleep(90 * time.Second)
			synctest.Wait()
			if err := call(bg, request(), nil); err != nil {
				t.Fatal(id, err)
			}
			n := len(asked)
			time.Sleep(time.Hour)
			synctest.Wait()
			if len(asked) != n {
				t.Errorf("%d: asked again after a success", id)
			}
		})
	}
}

// Telegram answers with an error for a long time, and messages keep coming.
// Each one makes gotd ask for the news.
func TestPauseAfterFailedNews(t *testing.T) {
	s := openStore(t, t.TempDir())
	if err := s.Update(bg, func(t *store.Tx) error {
		return errors.Join(t.PutAccount(1000, "", store.StateOK), t.PutUpdateState(1000, store.UpdateState{Pts: 1, Date: 1, Seq: 1}),
			t.PutPeer(1000, store.Peer{Peer: withAlice, AccessHash: 1}))
	}); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var times []time.Time
		broken := true
		run := follow(t, s, func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			mu.Lock()
			defer mu.Unlock()
			times = append(times, time.Now())
			if broken {
				return rpc(500, "INTERNAL")
			}
			out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifference{
				NewMessages: []tg.MessageClass{fromAlice(1, "missing")}, State: tg.UpdatesState{Pts: 1000, Date: 1, Seq: 1}}
			return nil
		})
		defer run.stop()
		for id := range 600 { // one per second, and the first update is missing
			go run.push(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: fromAlice(id+2, "next"), Pts: 3 + id, PtsCount: 1}}})
			time.Sleep(time.Second)
		}
		mu.Lock()
		if n := len(times); n < 10 || n > 16 {
			t.Errorf("asked %d times in ten minutes", n)
		}
		for i := 1; i < len(times); i++ {
			if gap, least := times[i].Sub(times[i-1]), min(privateRetry<<(i-1), maxPrivateRetry); gap < least || gap > least+5*time.Second {
				t.Errorf("request %d came %v after the one before, not %v", i+1, gap, least)
			}
		}
		broken = false
		mu.Unlock()
		time.Sleep(maxPrivateRetry + 5*time.Second)
		if current(s, withAlice, 1) == nil {
			t.Error("the missing message was not fetched when Telegram answered again")
		}
	})
}

// Each connection breaks soon after it was opened.
func TestConnectionsBreakSoon(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	w := &wires{}
	start(t, f, s, func(v *Service) { v.Telegram.Resolver = w.resolver() })
	ready(t, f, s, 1000)
	before := w.count()
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		w.cut()
	}
	if n := w.count() - before; n < 2 || n > 4 {
		t.Errorf("%d new connections in six seconds", n)
	}
	f.Happen(p, 'n', 1, fromAlice(1, "after that"))
	known(t, s, 1000, withAlice, 1, "after that")
}

func TestReconnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReconnection()
		next := func(want time.Duration) {
			t.Helper()
			if d := r.NextBackOff(); d != want {
				t.Errorf("%v instead of %v", d, want)
			}
		}
		opened := func(lasts time.Duration) { r.Reset(); time.Sleep(lasts) }
		for _, want := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
			opened(4 * time.Second)
			next(want * time.Second)
		}
		// No internet.
		for _, want := range []time.Duration{100, 200, 400, 800, 1600, 3200, 5000, 5000} {
			next(want * time.Millisecond)
		}
		opened(4 * time.Second)
		next(maxReconnect)
		opened(time.Minute)
		next(time.Second)
		next(100 * time.Millisecond)
	})
}

// Telegram demands to wait. This also holds for requests that are already
// waiting for their turn.
func TestWaitForTheOnesInLine(t *testing.T) {
	s := openStore(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		c, _ := testCalls(t, s, time.Second)
		begin := time.Now()
		var mu sync.Mutex
		var times []time.Duration
		call := c.Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
			mu.Lock()
			defer mu.Unlock()
			if times = append(times, time.Since(begin)); len(times) == 1 {
				return rpc(420, "FLOOD_WAIT_60")
			}
			return nil
		}))
		var all sync.WaitGroup
		for range 5 {
			all.Go(func() {
				if err := call(bg, &tg.UpdatesGetStateRequest{}, nil); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
		if len(times) != 6 || times[1] < time.Minute {
			t.Error("requests at", times)
		}
		for i := 2; i < len(times); i++ {
			if times[i]-times[i-1] < time.Second {
				t.Error("too fast after the wait:", times)
			}
		}
	})
}

// After an outage of the file servers, one refusal is still only one.
func TestRefusalAfterOutage(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, func(v *Service) { v.timing.retry = time.Millisecond })
	ready(t, f, s, 1000)
	for range maxRefusals - 1 {
		f.FailNext("upload.getFile", rpc(500, "INTERNAL"))
	}
	f.FailNext("upload.getFile", rpc(400, "SOMETHING"))
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "patience"), f.Document(71, []byte("x"), 2)))
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, "deleted u555#1 patience [available]\n")

	// But not for ever.
	for range maxRefusals {
		f.FailNext("upload.getFile", rpc(400, "SOMETHING"))
	}
	f.Happen(p, 'n', 2, withMedia(fromAlice(2, "refused"), f.Document(72, []byte("y"), 2)))
	f.Happen(p, 'd', 2, nil)
	expectEvents(t, s, 1000, "deleted u555#1 patience [available]\ndeleted u555#2 refused [unavailablefailed]\n")
}

// The transport itself says that there are too many connections. gotd would
// open the next one within seconds.
func TestTooManyConnections(t *testing.T) {
	t.Parallel()
	f, _, s := setup(t)
	f.mustLogin(s, phone)
	w := &wires{refuse: true}
	for range 2 { // also after a restart
		r := start(t, f, s, func(v *Service) { v.Telegram.Resolver = w.resolver() })
		eventually(t, "the first connection", func() bool { return w.count() > 0 })
		time.Sleep(3 * time.Second)
		r.stop()
	}
	if n := w.count(); n != 1 {
		t.Errorf("%d connections", n)
	}
	p, err := (&Service{Store: s, Log: slog.New(slog.DiscardHandler)}).pacer(bg, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := tgerr.AsFloodWait(p.refused(connSetup)); !ok || d < 40*time.Second || d > tooManyWait+2*time.Second {
		t.Error("waits", d)
	}

	// A person who logs in gets an answer.
	f.Options.Resolver = w.resolver()
	_, err = f.login(openStore(t, t.TempDir()), script(t, io.Discard))
	if err == nil || !strings.Contains(err.Error(), "wait 60 seconds") {
		t.Error(err)
	}
	if n := w.count(); n != 2 {
		t.Errorf("%d connections after the login", n)
	}
}
