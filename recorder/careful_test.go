package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"

	"ayugram-server/store"
	"ayugram-server/wire"
)

// These tests protect the account at Telegram, and private messages that exist
// only for a moment.

const channelDifference = "updates.getChannelDifference"

// within fails if something takes longer than it may.
func within(t testing.TB, d time.Duration, what string, ok func() bool) {
	t.Helper()
	begin := time.Now()
	eventually(t, what, ok)
	if took := time.Since(begin); took > d {
		t.Errorf("%s: only after %v", what, took)
	}
}

// Telegram refuses requests about channels, and the channels are busy. A
// private message that is deleted at once must be recorded all the same, also
// if the server is restarted meanwhile.
func TestFloodAndPrivateChats(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint("restart ", restart), func(t *testing.T) {
			t.Parallel()
			f, p, s := setup(t)
			for id := int64(300); id < 303; id++ {
				f.AddChannel(id, nil, p)
			}
			f.mustLogin(s, phone)
			r := start(t, f, s, nil)
			ready(t, f, s, 1000)
			r.stop()
			before := f.Count(channelDifference)
			for id := int64(300); id < 303; id++ {
				f.HappenIn(id, 'n', 1, inChannel(id, 1, "while the server was off"))
			}
			f.FailNext(channelDifference, rpc(420, "FLOOD_WAIT_600"))
			paced := func(v *Service) {
				v.timing.pace = func(method string, _ time.Time) time.Duration { return pace(method, time.Time{}) }
			}
			r = start(t, f, s, paced)
			eventually(t, "the refused request", func() bool { return f.Count(channelDifference) > before })
			for i := 2; i <= 26; i++ {
				for id := int64(300); id < 303; id++ {
					f.HappenIn(id, 'n', i, inChannel(id, i, "burst"))
				}
			}
			f.Happen(p, 'n', 1, fromAlice(1, "deleted at once"))
			known(t, s, 1000, withAlice, 1, "deleted at once")
			f.Happen(p, 'd', 1, nil)
			if restart {
				r.stop()
				start(t, f, s, paced)
			}
			expectEvents(t, s, 1000, "deleted u555#1 deleted at once\n")
			if n := f.Count(channelDifference) - before; n != 1 {
				t.Errorf("asked %d times about channels although Telegram demanded to wait", n)
			}
		})
	}
}

// Telegram reports a changed channel only once. The report must survive a
// restart of the server before it was the turn of the channel.
func TestReportSurvives(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	for id := int64(300); id < 303; id++ {
		f.AddChannel(id, nil, p)
	}
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	r.stop()
	for id := int64(300); id < 303; id++ {
		f.HappenIn(id, 'n', 1, inChannel(id, 1, "while the server was off"))
	}
	time.Sleep(1100 * time.Millisecond) // the reports go by the second
	f.FailNext(channelDifference, rpc(420, "FLOOD_WAIT_3"), rpc(420, "FLOOD_WAIT_3"), rpc(420, "FLOOD_WAIT_3"))
	r = start(t, f, s, nil)
	ready(t, f, s, 1000)
	eventually(t, "a refused request", func() bool { return f.Count(channelDifference) > 0 })
	time.Sleep(200 * time.Millisecond)
	r.stop()
	start(t, f, s, nil)
	for id := int64(300); id < 303; id++ {
		known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: id}, 1, "while the server was off")
	}
}

// An answer about a channel never comes, and the channel is busy.
func TestChannelWithoutAnswer(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		inThe := wire.Peer{Type: wire.Channel, ID: 300}
		if err := s.Update(bg, func(t *store.Tx) error {
			return errors.Join(t.PutAccount(1000, "", store.StateOK), t.PutUpdateState(1000, store.UpdateState{Pts: 1, Date: 1, Seq: 1}),
				t.PutPeer(1000, store.Peer{Peer: withAlice, AccessHash: 1}), t.PutPeer(1000, store.Peer{Peer: inThe, AccessHash: 1}), t.PutChannelPts(1000, 300, 1))
		}); err != nil {
			t.Fatal(err)
		}
		run := follow(t, s, func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
			if _, ok := in.(*tg.UpdatesGetChannelDifferenceRequest); ok {
				<-ctx.Done()
				return ctx.Err()
			}
			out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifferenceEmpty{Date: 1, Seq: 1}
			return nil
		})
		defer run.stop()
		time.Sleep(time.Second)
		for i := 1; i <= 25; i++ {
			go run.push(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: inChannel(300, i, "burst"), Pts: 1 + i, PtsCount: 1}}})
			time.Sleep(time.Millisecond)
		}
		go run.push(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: fromAlice(1, "private"), Pts: 2, PtsCount: 1}}})
		time.Sleep(20 * time.Second)
		if current(s, withAlice, 1) == nil || current(s, inThe, 25) == nil {
			t.Error("the messages were not stored after 20 seconds")
		}
	})
}

// Many channels changed while the server was off. They are asked about at the
// real pace, and private messages do not wait for that.
func TestManyChannels(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	const n = 45
	for id := int64(300); id < 300+n; id++ {
		f.AddChannel(id, nil, p)
	}
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	r.stop()
	for id := int64(300); id < 300+n; id++ {
		f.HappenIn(id, 'n', 1, inChannel(id, 1, "while the server was off"))
	}
	start(t, f, s, func(v *Service) {
		v.timing.pace = func(method string, _ time.Time) time.Duration { return pace(method, time.Time{}) }
	})
	ready(t, f, s, 1000)
	for i := 2; i <= 15; i++ {
		for id := int64(300); id < 300+n; id += 9 {
			f.HappenIn(id, 'n', i, inChannel(id, i, "burst"))
		}
	}
	f.Happen(p, 'n', 1, fromAlice(1, "private"))
	within(t, 5*time.Second, "the private message", func() bool { return current(s, withAlice, 1) != nil })
	if n := f.Count(channelDifference); n > 15 {
		t.Errorf("%d requests about channels in a few seconds", n)
	}
}

func current(s *store.Store, chat wire.Peer, id int) (m *wire.Message) {
	s.Update(bg, func(t *store.Tx) (err error) { m, err = t.Current(1000, chat, id); return err })
	return m
}

// gotd forgets a request that was made because Telegram reported a change, if
// it is refused. Then the server has to make it ask again.
func TestRefusedReport(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	inThe := wire.Peer{Type: wire.Channel, ID: 300}
	f.HappenIn(300, 'n', 1, inChannel(300, 1, "one"))
	known(t, s, 1000, inThe, 1, "one") // gotd follows the channel now
	eventually(t, "the first request", func() bool { return f.Count(channelDifference) == 1 })

	lost := func(change func()) {
		f.Mu.Lock()
		p.Quiet = true
		f.Mu.Unlock()
		change()
		f.Mu.Lock()
		p.Quiet = false
		f.Mu.Unlock()
	}
	lost(func() { f.HappenIn(300, 'n', 2, inChannel(300, 2, "two")) })
	f.FailNext(channelDifference, rpc(420, "FLOOD_WAIT_1"))
	f.Mu.Lock()
	f.Push(p, &tg.UpdateChannelTooLong{ChannelID: 300})
	f.Mu.Unlock()
	known(t, s, 1000, inThe, 2, "two")

	lost(func() { f.Happen(p, 'n', 1, fromAlice(1, "private")) })
	f.FailNext("updates.getDifference", rpc(420, "FLOOD_WAIT_1"))
	f.Mu.Lock()
	p.Server.Send(bg, p.Session, tgtest.MessageFromServer, &tg.UpdatesTooLong{})
	f.Mu.Unlock()
	known(t, s, 1000, withAlice, 1, "private")
}

// The beginning of a long rich message is stored at once. The rest may take as
// long as Telegram likes, also over a restart.
func TestRichFlood(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	f.FailNext("messages.getRichMessage", rpc(420, "FLOOD_WAIT_8"))
	m := fromAlice(1, "")
	m.SetRichMessage(tg.RichMessage{Part: true, Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextPlain{Text: "all of"}}}})
	f.Happen(p, 'n', 1, m)
	f.Happen(p, 'n', 2, fromAlice(2, "next"))
	within(t, 3*time.Second, "both messages", func() bool {
		m := current(s, withAlice, 1)
		return m != nil && m.Text == "all of" && current(s, withAlice, 2) != nil
	})
	// The request is counted before it is answered.
	eventually(t, "the refused request", func() bool { return strings.Contains(r.logs.String(), "Telegram asked to wait") })
	r.stop()
	start(t, f, s, nil)
	known(t, s, 1000, withAlice, 1, "all of the long text")
	if times := f.Times("messages.getRichMessage"); len(times) != 2 || times[1].Sub(times[0]) < 8*time.Second {
		t.Error(times)
	}
	if len(events(t, s, 1000)) != 0 {
		t.Error("nothing was edited")
	}
}

// A demanded wait must not be forgotten when the connection is built again.
func TestFloodAfterFailure(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	r.stop()
	before := f.Count(channelDifference)
	f.HappenIn(300, 'n', 1, inChannel(300, 1, "c-one"))
	f.FailNext(channelDifference, rpc(420, "FLOOD_WAIT_600"))
	r = start(t, f, s, nil)
	eventually(t, "the refused request", func() bool { return f.Count(channelDifference) > before })

	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(s.TempDir()), store.FileName)+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER broken BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END"); err != nil {
		t.Fatal(err)
	}
	f.Happen(p, 'n', 1, fromAlice(1, "one"))
	eventually(t, "a new connection", func() bool { return strings.Contains(r.logs.String(), "the connection to Telegram stopped") })
	if _, err := db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	known(t, s, 1000, withAlice, 1, "one")
	time.Sleep(3 * time.Second)
	if n := f.Count(channelDifference) - before; n != 1 {
		t.Errorf("asked %d times", n)
	}
}

// A new connection does not start with a fresh pace.
func TestPaceSurvivesConnection(t *testing.T) {
	s := openStore(t, t.TempDir())
	v := &Service{Store: s, Log: slog.New(slog.DiscardHandler)}
	var turns []time.Time
	for range 2 { // one for each connection
		p, err := v.pacer(bg, 1000)
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, p.book(channelDifference, time.Minute))
	}
	if gap := turns[1].Sub(turns[0]); gap < time.Minute {
		t.Errorf("only %v between the requests of two connections", gap)
	}
}

func TestLogOutFlood(t *testing.T) {
	t.Parallel()
	f, _, s := setup(t)
	f.mustLogin(s, phone)
	for range 20 {
		f.FailNext("auth.logOut", rpc(420, "FLOOD_WAIT_600"))
	}
	if err := s.Update(bg, func(t *store.Tx) error { _, err := t.RequestLogout(1000); return err }); err != nil {
		t.Fatal(err)
	}
	r := start(t, f, s, nil)
	eventually(t, "the refused logout", func() bool { return f.Count("auth.logOut") == 1 })
	time.Sleep(2 * time.Second)
	r.stop()
	// The logout command of another process.
	list, err := s.Sessions(bg)
	if err != nil || len(list) != 1 {
		t.Fatal(err, list)
	}
	v := &Service{Store: s, Log: slog.New(slog.DiscardHandler), Telegram: f.Options, Version: "test"}
	err = v.LogOut(bg, list[0])
	if d, ok := tgerr.AsFloodWait(err); !ok || d < 500*time.Second || d > 602*time.Second {
		t.Error(err)
	}
	if n := f.Count("auth.logOut"); n != 1 {
		t.Errorf("asked %d times", n)
	}
}

// Telegram refuses the setup of a connection. Only gotd sees that, and it would
// try again within seconds.
func TestSetupFlood(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	var mu sync.Mutex
	tries := map[int]int{} // by data centre
	refuse := 0
	var old tgtest.HandlerFunc = func(server *tgtest.Server, req *tgtest.Request) error {
		return server.SendResult(req, &tg.Config{ThisDC: req.DC, DCOptions: f.Cluster.List().Options})
	}
	f.Cluster.Common().HandleFunc(tg.HelpGetConfigRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		mu.Lock()
		defer mu.Unlock()
		tries[req.DC]++
		if req.DC == refuse {
			return server.SendErr(req, tgerr.New(420, "FLOOD_WAIT_600"))
		}
		return old(server, req)
	})

	// A data centre that only has files. The rest goes on.
	refuse = 4
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "with a file"), f.Document(81, []byte("content"), 4)))
	tried := func(dc int) func() bool { return func() bool { mu.Lock(); defer mu.Unlock(); return tries[dc] > 0 } }
	eventually(t, "the refused setup", tried(4))
	f.Happen(p, 'n', 2, fromAlice(2, "next"))
	known(t, s, 1000, withAlice, 2, "next")
	time.Sleep(3 * time.Second)
	r.stop()

	mu.Lock()
	if tries[4] != 1 {
		t.Errorf("tries: %v", tries)
	}
	refuse = 2
	clear(tries)
	mu.Unlock()
	for range 2 { // also after a restart
		r = start(t, f, s, nil)
		eventually(t, "the refused setup", tried(2))
		time.Sleep(3 * time.Second)
		r.stop()
	}
	mu.Lock()
	if tries[2] != 1 || tries[4] != 0 {
		t.Errorf("tries: %v", tries)
	}
	mu.Unlock()
	_, err := f.login(openStore(t, t.TempDir()), script(t, io.Discard))
	if err == nil || !strings.Contains(err.Error(), "wait 10 minutes") {
		t.Error(err)
	}
}

// TestDay follows many channels for two days of artificial time, at the real
// pace. Half of the channels changed while the server was off. Every three
// minutes a channel gets twelve messages at once, and then a private one comes.
func TestDay(t *testing.T) {
	for _, n := range []int{100, 300, 800, 2000} {
		t.Run(fmt.Sprint(n, " channels"), func(t *testing.T) {
			if n > 100 && testing.Short() {
				t.Skip()
			}
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				r := simulate(t, dir, n)
				t.Logf("%d channels: %d requests on the first day, %d of them in the first hour, %d on the second; %d private messages, the slowest after %v",
					n, r.first, r.hour, r.second, r.private, r.slowest)
				if r.slowest > time.Second {
					t.Error("private messages were delayed")
				}
				// Each quiet channel once in six hours, each changed one once at the
				// start, and each one once more at its first live update.
				if r.first > 6*n || r.second > 4*n {
					t.Error("too many requests")
				}
				if r.early > 0 {
					t.Errorf("%d channels were asked about again too early", r.early)
				}
			})
		})
	}
}

type dayResult struct {
	first, hour, second, private, early int
	slowest                             time.Duration
}

func simulate(t *testing.T, dir string, n int) (r dayResult) {
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ops := []func(*store.Tx) error{func(t *store.Tx) error {
		return errors.Join(t.PutAccount(1000, "", store.StateOK), t.PutUpdateState(1000, store.UpdateState{Pts: 1, Date: 1, Seq: 1}),
			t.PutPeer(1000, store.Peer{Peer: withAlice, AccessHash: 1}))
	}}
	for id := int64(1); id <= int64(n); id++ {
		ops = append(ops, func(t *store.Tx) error {
			return errors.Join(t.AddChannel(1000, id, 1, time.Now().Unix()), t.PutPeer(1000, store.Peer{Peer: wire.Peer{Type: wire.Channel, ID: id}, AccessHash: 1}))
		})
	}
	if err := s.Batch(bg, ops); err != nil {
		t.Fatal(err)
	}
	time.Sleep(8 * time.Hour) // the server was off

	var mu sync.Mutex
	pts := map[int64]int{} // of the channels, 0 for the private chats
	last := map[int64]time.Time{}
	reported := false
	begin := time.Now()
	run := follow(t, s, func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		time.Sleep(100 * time.Millisecond) // the way to Telegram and back
		mu.Lock()
		defer mu.Unlock()
		switch in := in.(type) {
		case *tg.UpdatesGetDifferenceRequest:
			d := &tg.UpdatesDifference{State: tg.UpdatesState{Pts: 1 + pts[0], Date: int(time.Now().Unix()), Seq: 1}}
			if !reported {
				reported = true
				for id := int64(1); id <= int64(n); id += 2 {
					pts[id] = 5
					d.OtherUpdates = append(d.OtherUpdates, &tg.UpdateChannelTooLong{ChannelID: id})
				}
			}
			out.(*tg.UpdatesDifferenceBox).Difference = d
		case *tg.UpdatesGetChannelDifferenceRequest:
			id := in.Channel.(*tg.InputChannel).ChannelID
			switch since := time.Since(begin); {
			case since < 24*time.Hour:
				r.first++
				if since < time.Hour {
					r.hour++
				}
			default:
				r.second++
			}
			if time.Since(last[id]) < 6*time.Hour {
				r.early++
			}
			last[id] = time.Now()
			out.(*tg.UpdatesChannelDifferenceBox).ChannelDifference = &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 1 + pts[id], Timeout: 1}
		}
		return nil
	})
	defer run.stop()
	time.Sleep(5 * time.Second)
	random := rand.New(rand.NewPCG(1, 2))
	for id := 1; time.Since(begin) < 48*time.Hour; id++ {
		channel := random.Int64N(int64(n)) + 1
		for i := range 12 {
			mu.Lock()
			pts[channel]++
			u := &tg.UpdateNewChannelMessage{Message: inChannel(channel, 100*id+i, "burst"), Pts: 1 + pts[channel], PtsCount: 1}
			mu.Unlock()
			go run.push(&tg.Updates{Updates: []tg.UpdateClass{u}})
			time.Sleep(time.Millisecond)
		}
		mu.Lock()
		pts[0]++
		u := &tg.UpdateNewMessage{Message: fromAlice(id, "private"), Pts: 1 + pts[0], PtsCount: 1}
		mu.Unlock()
		sent := time.Now()
		go run.push(&tg.Updates{Updates: []tg.UpdateClass{u}})
		r.private++
		for {
			time.Sleep(200 * time.Millisecond)
			if current(s, withAlice, id) != nil {
				break
			}
			if time.Since(sent) > 6*time.Hour {
				t.Fatal("a private message never arrived")
			}
		}
		r.slowest = max(r.slowest, time.Since(sent))
		time.Sleep(3*time.Minute - time.Since(sent))
	}
	return r
}

type followed struct {
	*calls
	push func(tg.UpdatesClass)
	stop func()
}

// follow runs the part of a connection that follows the updates. The watchdog
// must not notice anything.
func follow(t *testing.T, s *store.Store, answer telegram.InvokeFunc) followed {
	v := &Service{Store: s, Log: slog.New(slog.DiscardHandler), Limits: DefaultLimits(), timing: timing{pace: pace, tick: time.Second, quiet: quietChannel, silent: silentLoop, hanging: hanging}}
	a := newAccount(v, store.Session{Account: 1000})
	p, err := v.pacer(bg, 1000)
	if err != nil {
		t.Fatal(err)
	}
	c := newCalls(p, func(method string) time.Duration { return pace(method, time.Time{}) }, quietChannel)
	h := newHandler(a, tg.NewClient(c.Handle(answer)), c)
	ctx, cancel := context.WithCancel(bg)
	manager := a.manager(ctx, h, c)
	var all sync.WaitGroup
	a.connected.Store(1)
	c.sign()
	all.Go(func() { a.watch(ctx, func() { t.Error("the watchdog disturbs a healthy account") }, c, ctx.Done()) })
	all.Go(func() { a.follow(ctx, manager, c) })
	all.Go(func() { h.storeAhead(ctx) })
	all.Go(func() {
		if err := manager.Run(ctx, h.api, 1000, updates.AuthOptions{}); err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	})
	return followed{c, func(u tg.UpdatesClass) { h.before(manager).Handle(ctx, u) }, func() { cancel(); all.Wait() }}
}
