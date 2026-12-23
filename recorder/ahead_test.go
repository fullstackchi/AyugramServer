package recorder

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/tg"

	"ayugram-server/store"
	"ayugram-server/wire"
)

// These tests are about updates that are stored before gotd has sorted them.

// An update is missing, and Telegram demands to wait before the news. A message
// that comes and goes in that time is published at once, and the position waits.
func TestDeletedDuringFlood(t *testing.T) {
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
			position := func() int { v, _, _ := s.UpdateState(bg, 1000); return v.Pts }
			if channel {
				chat, method = wire.Peer{Type: wire.Channel, ID: 300}, channelDifference
				change = func(kind byte, id int, m *tg.Message) {
					if m != nil {
						m.PeerID = &tg.PeerChannel{ChannelID: 300}
					}
					f.HappenIn(300, kind, id, m)
				}
				position = func() int { v, _, _ := s.OneChannelPts(bg, 1000, 300); return v }
			}
			change('n', 1, fromAlice(1, "before"))
			known(t, s, 1000, chat, 1, "before")
			time.Sleep(500 * time.Millisecond)
			quiet := func(v bool) { f.Mu.Lock(); p.Quiet = v; f.Mu.Unlock() }
			quiet(true)
			change('n', 2, fromAlice(2, "missing"))
			quiet(false)
			f.FailNext(method, rpc(420, "FLOOD_WAIT_6"))
			at, asked := position(), f.Count(method)
			begin := time.Now()
			change('n', 3, fromAlice(3, "first text"))
			change('e', 3, editedAt(fromAlice(3, ""), 3000, "last text"))
			change('d', 3, nil)
			eventually(t, "both events", func() bool { return len(events(t, s, 1000)) == 2 })
			if d := time.Since(begin); d > 3*time.Second {
				t.Error("published after", d)
			}
			if now := position(); now != at {
				t.Errorf("the position moved from %d to %d", at, now)
			}
			known(t, s, 1000, chat, 2, "missing")
			eventually(t, "the new position", func() bool { return position() == at+4 })
			name := map[bool]string{true: "c300", false: "u555"}[channel]
			expectEvents(t, s, 1000, "edited "+name+"#3 first text\ndeleted "+name+"#3 last text\n")
			if n := f.Count(method) - asked; n != 2 {
				t.Errorf("asked %d times", n)
			}
		})
	}
}

// All updates about some messages arrive several times and in any order: only
// before gotd, or also behind the news that Telegram has already sent.
func TestRepeatedInAnyOrder(t *testing.T) {
	s := openStore(t, t.TempDir())
	const messages = 12
	for seed := range uint64(60) {
		account := int64(2000 + seed)
		newsFirst, spread := seed%2 == 1, seed%3 == 0
		if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(account, "", store.StateOK) }); err != nil {
			t.Fatal(err)
		}
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 1))
			log, _ := newLog(t)
			a := newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits(), timing: timing{tick: time.Second}}, store.Session{Account: account})
			h := newHandler(a, nil, nil)
			var sorted []tg.UpdateClass
			pts := 1
			add := func(u tg.UpdateClass) { sorted = append(sorted, u); pts++ }
			for id := 1; id <= messages; id++ {
				add(&tg.UpdateNewMessage{Message: fromAlice(id, "one"), Pts: pts, PtsCount: 1})
				add(&tg.UpdateEditMessage{Message: editedAt(fromAlice(id, ""), 3000, "two"), Pts: pts, PtsCount: 1})
				add(&tg.UpdateEditMessage{Message: editedAt(fromAlice(id, ""), 4000, "three"), Pts: pts, PtsCount: 1})
				if id%2 == 0 {
					add(&tg.UpdateDeleteMessages{Messages: []int{id}, Pts: pts, PtsCount: 1})
				}
			}
			ctx, cancel := context.WithCancel(bg)
			done := make(chan struct{})
			go func() { defer close(done); h.storeAhead(ctx) }()
			news := func() { // only the last state, and nothing of a deleted message
				u := &tg.Updates{}
				for id := 1; id <= messages; id++ {
					if id%2 == 0 {
						u.Updates = append(u.Updates, &tg.UpdateDeleteMessages{Messages: []int{id}})
					} else {
						u.Updates = append(u.Updates, &tg.UpdateNewMessage{Message: editedAt(fromAlice(id, ""), 4000, "three")})
					}
				}
				if err := h.Handle(ctx, u); err != nil {
					t.Error(err)
				}
			}
			if newsFirst {
				news()
			}
			for range 3 {
				for _, i := range random.Perm(len(sorted)) {
					h.look(&tg.Updates{Updates: []tg.UpdateClass{sorted[i]}})
					if spread && random.IntN(4) == 0 {
						time.Sleep(time.Duration(random.IntN(20)) * time.Millisecond)
					}
				}
				time.Sleep(5 * time.Second)
			}
			if !newsFirst { // gotd delivers everything in order, too
				if err := h.Handle(ctx, &tg.Updates{Updates: sorted}); err != nil {
					t.Error(err)
				}
				news()
			}
			cancel()
			<-done

			deleted, edited := map[int]int{}, map[string]int{}
			for _, e := range events(t, s, account) {
				m := e.Message
				if e.Type == wire.Deleted {
					deleted[m.ID]++
					if m.Text != "three" {
						t.Errorf("seed %d: message %d was deleted with the text %q", seed, m.ID, m.Text)
					}
					continue
				}
				edited[fmt.Sprint(m.ID, m.Text)]++
				if m.Text == "three" {
					t.Errorf("seed %d: message %d: an older text replaced a newer one", seed, m.ID)
				}
			}
			for id := 1; id <= messages; id++ {
				if deleted[id] != 1-id%2 {
					t.Errorf("seed %d: message %d has %d deletions", seed, id, deleted[id])
				}
				for _, text := range []string{"one", "two"} {
					n := edited[fmt.Sprint(id, text)]
					// The news hide the older versions of a message that still exists.
					if n > 1 || n == 0 && !(newsFirst && id%2 == 1) {
						t.Errorf("seed %d: message %d has %d edits of %q", seed, id, n, text)
					}
				}
				var m *wire.Message
				if err := s.Update(bg, func(t *store.Tx) (err error) { m, err = t.Current(account, withAlice, id); return err }); err != nil {
					t.Fatal(err)
				}
				if id%2 == 0 && m != nil || id%2 == 1 && (m == nil || m.Text != "three") {
					t.Errorf("seed %d: message %d is %v", seed, id, m)
				}
			}
		})
	}
}

// A deletion is due, and the edit before it arrived a moment later.
func TestEditBehindDeletion(t *testing.T) {
	s := openStore(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		log, _ := newLog(t)
		h := newHandler(newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits()}, store.Session{Account: 1000}), nil, nil)
		arrive := func(u tg.UpdateClass) { h.look(&tg.Updates{Updates: []tg.UpdateClass{u}}) }
		if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(1000, "", store.StateOK) }); err != nil {
			t.Fatal(err)
		}
		arrive(&tg.UpdateNewMessage{Message: fromAlice(1, "one"), Pts: 2, PtsCount: 1})
		arrive(&tg.UpdateDeleteMessages{Messages: []int{1}, Pts: 4, PtsCount: 1})
		time.Sleep(100 * time.Millisecond)
		arrive(&tg.UpdateEditMessage{Message: editedAt(fromAlice(1, ""), 3000, "two"), Pts: 3, PtsCount: 1})
		time.Sleep(950 * time.Millisecond)
		h.storeEarly(bg, time.Second)
		expectEvents(t, s, 1000, "edited u555#1 one\ndeleted u555#1 two\n")
	})
}

// The news already said that a message is deleted. Later Telegram repeats only
// its content, and then the connection ends.
func TestContentAfterDeletion(t *testing.T) {
	s := openStore(t, t.TempDir())
	if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(1000, "", store.StateOK) }); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		log, _ := newLog(t)
		h := newHandler(newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits(), timing: timing{tick: time.Second}}, store.Session{Account: 1000}), nil, nil)
		ctx, cancel := context.WithCancel(bg)
		done := make(chan struct{})
		go func() { defer close(done); h.storeAhead(ctx) }()
		deleted := time.Now().Unix()
		if err := h.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateDeleteMessages{Messages: []int{1, 2}}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		repeat := func(id int) {
			h.look(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateEditMessage{Message: editedAt(fromAlice(id, ""), 3000, "two"), Pts: 3 * id, PtsCount: 1}}})
			h.look(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: fromAlice(id, "one"), Pts: 3*id - 1, PtsCount: 1}}})
		}
		repeat(1)
		time.Sleep(5 * time.Second)
		expectEvents(t, s, 1000, "edited u555#1 one\ndeleted u555#1 two\n")
		repeat(2)
		time.Sleep(100 * time.Millisecond)
		cancel()
		<-done
		expectEvents(t, s, 1000, "edited u555#1 one\ndeleted u555#1 two\nedited u555#2 one\ndeleted u555#2 two\n")
		if at := events(t, s, 1000)[1].DeletedAt; at != deleted {
			t.Errorf("deleted at %d instead of %d", at, deleted)
		}
	})
}

// A late repetition of an old state must not bring back its timer.
func TestLateTimer(t *testing.T) {
	s := openStore(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		log, _ := newLog(t)
		h := newHandler(newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits(), timing: timing{tick: time.Second}}, store.Session{Account: 1000}), nil, nil)
		first := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: timedMessage(1, "stays", 3), Pts: 2, PtsCount: 1}}}
		h.look(first)
		h.storeEarly(bg, time.Second)
		if err := h.Handle(bg, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateEditMessage{Message: fromAlice(1, "stays")}}}); err != nil {
			t.Fatal(err)
		}
		h.look(first)
		h.storeEarly(bg, time.Second)
		if l, err := s.Expired(bg, 1000, time.Now().Unix()+100, store.Expired{}, 10); err != nil || len(l) != 0 {
			t.Error(l, err)
		}
	})
}

// Storing everything twice must not ask Telegram twice. The two requests for the
// news belong to the missing update.
func TestAheadAsksNothing(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	before := map[string]int{}
	for _, m := range []string{"updates.getDifference", "help.getAppConfig", "messages.getRichMessage", "upload.getFile"} {
		before[m] = f.Count(m)
	}
	m := fromAlice(1, "")
	m.SetRichMessage(tg.RichMessage{Part: true, Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextPlain{Text: "all of"}}}})
	f.FailNext("messages.getRichMessage", rpc(400, "SOMETHING"))
	f.FailNext("updates.getDifference", rpc(420, "FLOOD_WAIT_4"))
	f.Mu.Lock()
	p.Quiet = true
	f.Mu.Unlock()
	f.Happen(p, 'n', 3, fromAlice(3, "missing"))
	f.Mu.Lock()
	p.Quiet = false
	f.Mu.Unlock()
	f.Happen(p, 'n', 1, m)
	f.Happen(p, 'n', 2, withMedia(fromAlice(2, "with a file"), f.Document(73, []byte("x"), 2)))
	f.Happen(p, 'd', 2, nil)
	expectEvents(t, s, 1000, "deleted u555#2 with a file [available]\n")
	time.Sleep(time.Second)
	known(t, s, 1000, withAlice, 3, "missing") // with the news, which also repeat message 1
	time.Sleep(time.Second)
	for m, want := range map[string]int{"updates.getDifference": 2, "help.getAppConfig": 0, "messages.getRichMessage": 1, "upload.getFile": 1} {
		if n := f.Count(m) - before[m]; n != want {
			t.Errorf("%s: %d requests instead of %d", m, n, want)
		}
	}
}

// A message is known, its edit has just arrived, and the news from Telegram
// contain only the deletion.
func TestEditHiddenByNews(t *testing.T) {
	for _, age := range []time.Duration{0, 500 * time.Millisecond} {
		s := openStore(t, t.TempDir())
		synctest.Test(t, func(t *testing.T) {
			log, _ := newLog(t)
			h := newHandler(newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits(), timing: timing{tick: time.Second}}, store.Session{Account: 1000}), nil, nil)
			if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(1000, "", store.StateOK) }); err != nil {
				t.Fatal(err)
			}
			news := func(u ...tg.UpdateClass) {
				if err := h.Handle(bg, &tg.Updates{Updates: u}); err != nil {
					t.Fatal(err)
				}
			}
			news(&tg.UpdateNewMessage{Message: fromAlice(1, "one")}, &tg.UpdateNewChannelMessage{Message: inChannel(300, 1, "one")})
			h.look(&tg.Updates{Updates: []tg.UpdateClass{
				&tg.UpdateEditMessage{Message: editedAt(fromAlice(1, ""), 4000, "three"), Pts: 4, PtsCount: 1},
				&tg.UpdateEditMessage{Message: editedAt(fromAlice(1, ""), 3000, "two"), Pts: 3, PtsCount: 1},
				&tg.UpdateEditChannelMessage{Message: editedAt(inChannel(300, 1, ""), 3000, "two"), Pts: 3, PtsCount: 1},
			}})
			time.Sleep(age)
			h.storeEarly(bg, time.Second)
			news(&tg.UpdateDeleteMessages{Messages: []int{1}})
			want := "edited u555#1 one\nedited u555#1 two\ndeleted u555#1 three\n"
			expectEvents(t, s, 1000, want)
			news(&tg.UpdateDeleteChannelMessages{ChannelID: 300, Messages: []int{1}})
			time.Sleep(5 * time.Second)
			h.storeEarly(bg, time.Second)
			expectEvents(t, s, 1000, want+"edited c300#1 one\ndeleted c300#1 two\n")
		})
	}
}

// The same while the edit is no longer waiting, but not yet in the database.
func TestEditBeingStored(t *testing.T) {
	s := openStore(t, t.TempDir())
	log, _ := newLog(t)
	h := newHandler(newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits(), timing: timing{tick: time.Second}}, store.Session{Account: 1000}), nil, nil)
	if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(1000, "", store.StateOK) }); err != nil {
		t.Fatal(err)
	}
	const many = 350 // more than one transaction
	known, edits := &tg.Updates{}, &tg.Updates{}
	for id := 1; id <= many; id++ {
		known.Updates = append(known.Updates, &tg.UpdateNewMessage{Message: fromAlice(id, "one")})
		edits.Updates = append(edits.Updates, &tg.UpdateEditMessage{Message: editedAt(fromAlice(id, ""), 3000, "two"), Pts: 1 + id, PtsCount: 1})
	}
	if err := h.Handle(bg, known); err != nil {
		t.Fatal(err)
	}
	h.look(edits)
	busy, free := make(chan struct{}), make(chan struct{})
	var all sync.WaitGroup
	all.Go(func() { s.Update(bg, func(*store.Tx) error { close(busy); <-free; return nil }) })
	<-busy
	all.Go(func() { h.storeEarly(bg, 0) })
	eventually(t, "nothing waits any more", func() bool { h.ahead.mu.Lock(); defer h.ahead.mu.Unlock(); return len(h.ahead.waiting) == 0 })
	all.Go(func() {
		if err := h.Handle(bg, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateDeleteMessages{Messages: []int{many}}}}); err != nil {
			t.Error(err)
		}
	})
	time.Sleep(100 * time.Millisecond)
	close(free)
	all.Wait()
	list := events(t, s, 1000)
	if n := len(list); n != many+1 || list[n-1].Type != wire.Deleted || list[n-1].Message.Text != "two" {
		t.Errorf("%d events, the last one: %+v", n, list[n-1].Message)
	}
}

// The news that a message no longer has a timer, or another one, arrive after
// the list of the ended timers was read.
func TestTimerRemovedMeanwhile(t *testing.T) {
	s := openStore(t, t.TempDir())
	log, _ := newLog(t)
	a := newAccount(&Service{Store: s, Log: log, Limits: DefaultLimits(), timing: timing{tick: time.Second}}, store.Session{Account: 1000})
	h := newHandler(a, nil, nil)
	if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(1000, "", store.StateOK) }); err != nil {
		t.Fatal(err)
	}
	with := func(id, timer int) tg.UpdateClass {
		m := inChannel(300, id, "text")
		if timer != 0 {
			m.SetTTLPeriod(timer)
		}
		return &tg.UpdateNewChannelMessage{Message: m}
	}
	if err := h.Handle(bg, &tg.Updates{Updates: []tg.UpdateClass{with(1, 60), with(2, 60), with(3, 60)}}); err != nil {
		t.Fatal(err)
	}
	list, err := s.Expired(bg, 1000, time.Now().Unix(), store.Expired{}, 10)
	if err != nil || len(list) != 3 {
		t.Fatal(list, err)
	}
	if err := h.Handle(bg, &tg.Updates{Updates: []tg.UpdateClass{with(1, 0), with(2, 1<<30)}}); err != nil {
		t.Fatal(err)
	}
	if err := a.expire(bg, 1000, list); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, s, 1000, "deleted c300#3 text\n")
}
