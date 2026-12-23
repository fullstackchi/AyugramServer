package recorder

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"

	"ayugram-server/faketg"
	"ayugram-server/store"
	"ayugram-server/wire"
)

const phone = "12025550100"

var bg = context.Background()

func quick() timing {
	return timing{
		pace: func(string, time.Time) time.Duration { return 0 },
		tick: 50 * time.Millisecond, restart: 50 * time.Millisecond, retry: 100 * time.Millisecond, quiet: quietChannel, silent: silentLoop, hanging: hanging,
	}
}

type running struct {
	*Service
	logs *logs
	stop func() // and wait
}

func start(t testing.TB, f *fake, s *store.Store, change func(*Service)) *running {
	f.Forget()
	log, lines := newLog(t)
	v := &Service{Store: s, Log: log, Limits: DefaultLimits(), Telegram: f.Options, Version: "test", timing: quick()}
	v.Limits.MinFree = 0
	if change != nil {
		change(v)
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- v.Run(ctx) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the service does not stop")
		}
	}
	t.Cleanup(stop)
	return &running{v, lines, stop}
}

func eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("this never happened: %s", what)
}

func events(t testing.TB, s *store.Store, account int64) (list []wire.Event) {
	t.Helper()
	p, err := s.Events(bg, account, "", 0, "", 0)
	if !errors.Is(err, store.ErrPosition) {
		t.Fatal(err)
	}
	if p, err = s.Events(bg, account, p.LogID, 0, "", 10000); err != nil {
		t.Fatal(err)
	}
	for _, raw := range p.Events {
		var e wire.Event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		list = append(list, e)
	}
	return list
}

func summary(list []wire.Event) string {
	var b strings.Builder
	for _, e := range list {
		fmt.Fprintf(&b, "%s %s%d#%d %s", e.Type, e.Message.Chat.Type[:1], e.Message.Chat.ID, e.Message.ID, e.Message.Text)
		for _, m := range e.Message.Files() {
			fmt.Fprintf(&b, " [%s%s]", m.File.Status, m.File.Reason)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func expectEvents(t testing.TB, s *store.Store, account int64, want string) {
	t.Helper()
	want = strings.TrimLeft(want, "\n")
	got := ""
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got = summary(events(t, s, account)); len(got) >= len(want) {
			break
		}
	}
	if got != want {
		t.Fatalf("events of %d:\n%s\ninstead of:\n%s", account, got, want)
	}
}

// known waits until the current text of a message is stored.
func known(t testing.TB, s *store.Store, account int64, chat wire.Peer, id int, text string) *wire.Message {
	t.Helper()
	var m *wire.Message
	eventually(t, fmt.Sprintf("message %d is %q", id, text), func() bool {
		err := s.Update(bg, func(t *store.Tx) (err error) { m, err = t.Current(account, chat, id); return err })
		return err == nil && m != nil && m.Text == text
	})
	return m
}

// ready waits until the news of the account arrive. What happens and is undone
// before that is not seen, as after a downtime.
func ready(t testing.TB, f *fake, s *store.Store, account int64) {
	t.Helper()
	eventually(t, "the account is connected and its channels are known", func() bool {
		return state(t, s, account) == store.StateOK && listed(s, account) && f.Follows(account)
	})
}

func listed(s *store.Store, account int64) bool {
	list, _ := s.Sessions(bg)
	return slices.ContainsFunc(list, func(v store.Session) bool { return v.Account == account && v.Listed })
}

func state(t testing.TB, s *store.Store, account int64) string {
	t.Helper()
	list, err := s.Accounts(bg)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.UserID == account {
			return a.State
		}
	}
	return ""
}

var withAlice = wire.Peer{Type: wire.User, ID: alice}

func fromAlice(id int, text string) *tg.Message {
	return &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: alice}, Date: 2000 + id, Message: text}
}

func editedAt(m *tg.Message, date int, text string) *tg.Message {
	c := *m
	c.Message, c.EditDate = text, date
	c.SetFlags()
	return &c
}

func inChannel(channel int64, id int, text string) *tg.Message {
	m := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: channel}, Date: 2000 + id, Message: text}
	m.SetFromID(&tg.PeerUser{UserID: alice})
	return m
}

func setup(t testing.TB) (*fake, *faketg.Person, *store.Store) {
	f := newFake(t)
	p := f.Add(phone, 1000)
	s := openStore(t, t.TempDir())
	return f, p, s
}

func TestRecord(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)

	hello := fromAlice(1, "hello")
	f.Happen(p, 'n', 1, hello)
	known(t, s, 1000, withAlice, 1, "hello")
	f.Happen(p, 'e', 1, editedAt(hello, 3000, "hello!"))
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, `
edited u555#1 hello
deleted u555#1 hello!
`)
	list := events(t, s, 1000)
	if m := list[0].Message; m.Chat.Name != "Alice Smith" || m.Chat.Username != "alice" || m.From.ID != alice || m.Out || list[0].ReplacedAt != 3000 {
		t.Errorf("%+v", list[0])
	}
	if d := time.Now().Unix() - list[1].DeletedAt; d < 0 || d > 30 {
		t.Errorf("deleted at %d", list[1].DeletedAt)
	}

	// A small group has the same numbering as private chats, a channel its own.
	group := &tg.Message{ID: 2, PeerID: &tg.PeerChat{ChatID: 70}, Date: 2002, Message: "in a group"}
	group.SetFromID(&tg.PeerUser{UserID: alice})
	f.Happen(p, 'n', 2, group)
	f.HappenIn(300, 'n', 2, inChannel(300, 2, "in a channel"))
	known(t, s, 1000, wire.Peer{Type: wire.Group, ID: 70}, 2, "in a group")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 2, "in a channel")
	f.Happen(p, 'd', 2, nil)
	expectEvents(t, s, 1000, `
edited u555#1 hello
deleted u555#1 hello!
deleted g70#2 in a group
`)
	f.HappenIn(300, 'd', 2, nil)
	expectEvents(t, s, 1000, `
edited u555#1 hello
deleted u555#1 hello!
deleted g70#2 in a group
deleted c300#2 in a channel
`)
}

// While the server is off, Telegram keeps only the last state. Everything
// that can still be known must arrive after a start, once.
func TestDowntime(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	for id := 1; id <= 3; id++ {
		f.Happen(p, 'n', id, fromAlice(id, fmt.Sprint("m", id)))
		f.HappenIn(300, 'n', id, inChannel(300, id, fmt.Sprint("c", id)))
	}
	known(t, s, 1000, withAlice, 3, "m3")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 3, "c3")
	r.stop()

	f.Happen(p, 'e', 1, editedAt(fromAlice(1, ""), 3000, "m1 new"))
	f.Happen(p, 'd', 2, nil)
	f.Happen(p, 'n', 4, fromAlice(4, "m4"))
	f.Happen(p, 'n', 5, fromAlice(5, "never seen"))
	f.Happen(p, 'd', 5, nil)
	f.HappenIn(300, 'd', 3, nil)
	f.HappenIn(300, 'n', 4, inChannel(300, 4, "c4"))

	for range 2 { // a second start must not repeat anything
		r = start(t, f, s, nil)
		known(t, s, 1000, withAlice, 4, "m4")
		known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 4, "c4")
		eventually(t, "three events", func() bool { return len(events(t, s, 1000)) >= 3 })
		list := strings.Split(summary(events(t, s, 1000)), "\n")
		slices.Sort(list)
		if got := strings.Join(list, "\n"); got != "\ndeleted c300#3 c3\ndeleted u555#2 m2\nedited u555#1 m1" {
			t.Fatal(got)
		}
		r.stop()
	}
	if n := f.Count("updates.getState"); n != 1 {
		t.Errorf("the position was taken from Telegram %d times", n)
	}
}

// Lost pushes leave a gap in the numbering.
func TestGap(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	f.Happen(p, 'n', 1, fromAlice(1, "one"))
	known(t, s, 1000, withAlice, 1, "one")
	f.HappenIn(300, 'n', 1, inChannel(300, 1, "c-one"))
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 1, "c-one")
	quiet := func(v bool) { f.Mu.Lock(); p.Quiet = v; f.Mu.Unlock() }
	quiet(true)
	f.Happen(p, 'd', 1, nil)
	quiet(false)
	f.Happen(p, 'n', 2, fromAlice(2, "two"))
	expectEvents(t, s, 1000, "deleted u555#1 one\n")
	quiet(true)
	f.HappenIn(300, 'd', 1, nil)
	quiet(false)
	f.HappenIn(300, 'n', 2, inChannel(300, 2, "c-two"))
	expectEvents(t, s, 1000, "deleted u555#1 one\ndeleted c300#1 c-one\n")
	known(t, s, 1000, withAlice, 2, "two")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 2, "c-two")
}

// Too much happened in a channel. Only the newest messages can be had.
func TestChannelTooLong(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	c := f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	r.stop()
	f.HappenIn(300, 'n', 8, inChannel(300, 8, "eight"))
	f.HappenIn(300, 'n', 9, inChannel(300, 9, "nine"))
	f.Mu.Lock()
	c.TooLong = true
	f.Mu.Unlock()
	r = start(t, f, s, nil)
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 9, "nine")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 8, "eight")
	eventually(t, "a line in the log", func() bool { return strings.Contains(r.logs.String(), "too much happened in a channel") })
	f.HappenIn(300, 'd', 9, nil)
	expectEvents(t, s, 1000, "deleted c300#9 nine\n")
}

// Private messages of two people often have the same ids, and both may be in
// the same channel.
func TestTwoAccounts(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	q := f.Add("12025550200", 2000)
	q.Home = 4 // another data centre than the one that is asked first
	f.AddChannel(300, nil, p, q)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	f.mustLogin(s, "12025550200") // while the service runs
	ready(t, f, s, 2000)
	if at := f.Home(2000); at != 4 {
		t.Errorf("the second account is connected to data centre %d", at)
	}
	f.Happen(p, 'n', 7, fromAlice(7, "for the first"))
	f.Happen(q, 'n', 7, fromAlice(7, "for the second"))
	f.HappenIn(300, 'n', 7, inChannel(300, 7, "for both"))
	for id, text := range map[int64]string{1000: "for the first", 2000: "for the second"} {
		known(t, s, id, withAlice, 7, text)
		known(t, s, id, wire.Peer{Type: wire.Channel, ID: 300}, 7, "for both")
	}
	f.Happen(p, 'd', 7, nil)
	expectEvents(t, s, 1000, "deleted u555#7 for the first\n")
	if list := events(t, s, 2000); len(list) != 0 {
		t.Fatal(summary(list))
	}
	f.HappenIn(300, 'd', 7, nil)
	expectEvents(t, s, 1000, "deleted u555#7 for the first\ndeleted c300#7 for both\n")
	expectEvents(t, s, 2000, "deleted c300#7 for both\n")

	// One lost login must not disturb the other account.
	f.Revoke(q)
	eventually(t, "the loss is noticed", func() bool { return state(t, s, 2000) == store.StateLoginRequired })
	f.Happen(p, 'n', 8, fromAlice(8, "still here"))
	known(t, s, 1000, withAlice, 8, "still here")
	if state(t, s, 1000) != store.StateOK {
		t.Error("the first account is disturbed")
	}
}

func TestRevoked(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "while running", false: "while off"}[running], func(t *testing.T) {
			t.Parallel()
			f, p, s := setup(t)
			f.mustLogin(s, phone)
			r := start(t, f, s, nil)
			ready(t, f, s, 1000)
			timed := fromAlice(1, "with a timer")
			timed.Date = int(time.Now().Unix())
			timed.SetTTLPeriod(4)
			f.Happen(p, 'n', 1, timed)
			f.Happen(p, 'n', 2, fromAlice(2, "stays"))
			known(t, s, 1000, withAlice, 2, "stays")
			if running {
				f.Revoke(p)
			} else {
				r.stop()
				f.Revoke(p)
				start(t, f, s, nil)
			}
			eventually(t, "the loss is noticed", func() bool { return state(t, s, 1000) == store.StateLoginRequired })
			time.Sleep(300 * time.Millisecond)
			before := len(f.Times("users.getUsers"))
			time.Sleep(time.Second)
			if n := len(f.Times("users.getUsers")); n != before {
				t.Errorf("the server keeps asking: %d", n-before)
			}
			// Its timers go on.
			expectEvents(t, s, 1000, "deleted u555#1 with a timer\n")

			// The same person logs in again. Nothing is missing.
			f.Happen(p, 'd', 2, nil)
			f.mustLogin(s, phone)
			expectEvents(t, s, 1000, "deleted u555#1 with a timer\ndeleted u555#2 stays\n")
			ready(t, f, s, 1000)
		})
	}
}

func TestTimer(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	now := int(time.Now().Unix())
	timed := func(id, seconds int, text string) *tg.Message {
		m := fromAlice(id, text)
		m.Date = now
		m.SetTTLPeriod(seconds)
		return m
	}
	f.Happen(p, 'n', 1, timed(1, 3, "three seconds"))
	f.Happen(p, 'n', 2, timed(2, 1000, "long"))
	f.Happen(p, 'n', 3, timed(3, 3, "the timer is removed"))
	free := editedAt(timed(3, 3, ""), 0, "the timer is removed")
	free.TTLPeriod = 0
	free.Flags.Unset(25)
	f.Happen(p, 'e', 3, free)
	expectEvents(t, s, 1000, "deleted u555#1 three seconds\n")
	if at := events(t, s, 1000)[0].DeletedAt; at != int64(now+3) {
		t.Errorf("deleted at %d instead of %d", at, now+3)
	}
	// Telegram reports the same deletion later.
	f.Happen(p, 'd', 1, nil)
	f.Happen(p, 'n', 4, fromAlice(4, "later"))
	known(t, s, 1000, withAlice, 4, "later")
	expectEvents(t, s, 1000, "deleted u555#1 three seconds\n")
}

func withMedia(m *tg.Message, media tg.MessageMediaClass) *tg.Message {
	m.SetMedia(media)
	return m
}

func content(t testing.TB, s *store.Store, m *wire.Media) []byte {
	t.Helper()
	file, _, err := s.OpenFile(bg, m.File.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	b, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSelfDestruct(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "look"), f.Photo(41, []byte("a photo that disappears"), 2, 10)))
	known(t, s, 1000, withAlice, 1, "look")
	f.Happen(p, 'r', 1, nil)
	expectEvents(t, s, 1000, "edited u555#1 look [available]\n")
	e := events(t, s, 1000)[0]
	if d := time.Now().Unix() - e.ReplacedAt; d < 0 || d > 30 || e.Message.Media.TTLSeconds != 10 || string(content(t, s, e.Message.Media)) != "a photo that disappears" {
		t.Errorf("%+v", e.Message.Media)
	}
}

func random(n int) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{1})
	r.Read(b)
	return b
}

func TestFiles(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, func(c *tg.Channel) { c.Megagroup = false; c.Broadcast = true }, p)
	f.mustLogin(s, phone)
	start(t, f, s, func(v *Service) { v.Limits.File = 3 << 20; v.Limits.BroadcastFile = 1000 })
	ready(t, f, s, 1000)

	big := random(2<<20 + 77)
	exact := random(partSize)
	send := func(id int, media tg.MessageMediaClass) { f.Happen(p, 'n', id, withMedia(fromAlice(id, ""), media)) }
	send(1, f.Document(51, big, 4)) // another data centre
	send(2, f.Document(52, exact, 2))
	send(3, f.Document(53, random(3<<20+1), 2)) // over the limit
	wrong := f.Photo(54, []byte("larger than announced"), 2, 0)
	wrong.Photo.(*tg.Photo).Sizes[1].(*tg.PhotoSize).Size = 5
	send(4, wrong)
	post := withMedia(&tg.Message{ID: 5, PeerID: &tg.PeerChannel{ChannelID: 300}, Date: 2005, Post: true}, f.Document(55, random(1001), 2))
	f.HappenIn(300, 'n', 5, post)

	// The reference of this one is too old. The message knows a new one.
	media := f.Document(56, []byte("renewed"), 2)
	f.Mu.Lock()
	f.Files[56].Reference = []byte("ref2")
	f.Mu.Unlock()
	fresh := *media.Document.(*tg.Document)
	send(6, media)
	f.Mu.Lock()
	fresh.FileReference = []byte("ref2")
	now := &tg.MessageMediaDocument{}
	now.SetDocument(&fresh)
	m := withMedia(fromAlice(6, ""), now)
	m.SetFlags()
	p.Box.Messages[6] = m
	f.Mu.Unlock()

	eventually(t, "the last message", func() bool {
		var m *wire.Message
		s.Update(bg, func(t *store.Tx) (err error) { m, err = t.Current(1000, withAlice, 6); return err })
		return m != nil
	})
	eventually(t, "an empty queue", func() bool {
		list, err := s.Sources(bg, 1000, time.Now().Unix()+1e6, 1<<40, 10)
		return err == nil && len(list) == 0
	})
	for id := 1; id <= 6; id++ {
		if id != 5 {
			f.Happen(p, 'd', id, nil)
		}
	}
	expectEvents(t, s, 1000, `
deleted u555#1  [available]
deleted u555#2  [available]
deleted u555#3  [unavailabletoo_large]
deleted u555#4  [available]
deleted u555#6  [available]
`)
	f.HappenIn(300, 'd', 5, nil)
	eventually(t, "six events", func() bool { return len(events(t, s, 1000)) == 6 })
	list := events(t, s, 1000)
	if got := summary(list[5:]); got != "deleted c300#5  [unavailabletoo_large]\n" {
		t.Error(got)
	}
	for i, want := range [][]byte{big, exact, nil, []byte("larger than announced"), []byte("renewed")} {
		if want != nil && !bytes.Equal(content(t, s, list[i].Message.Media), want) {
			t.Errorf("file %d is wrong", i+1)
		}
	}
	if f.Count("messages.getMessages") != 1 {
		t.Errorf("%d messages were fetched again", f.Count("messages.getMessages"))
	}
}

// A stop or a failure in the middle of a file must not start it again.
func TestResume(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	big := random(8*partSize + 5)
	media := f.Document(61, big, 2)
	f.Mu.Lock()
	f.Files[61].UrgentCut = 5 * partSize
	f.Mu.Unlock()
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "big"), media))
	eventually(t, "the failure", func() bool { return strings.Contains(r.logs.String(), "a download failed") })
	r.stop()
	start(t, f, s, nil)
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, "deleted u555#1 big [available]\n")
	if !bytes.Equal(content(t, s, events(t, s, 1000)[0].Message.Media), big) {
		t.Error("the file is wrong")
	}
	// 5 parts, the failure, then the last 4.
	if n := f.Count("upload.getFile"); n > 11 {
		t.Errorf("%d parts were requested for 9", n)
	}
}

// A file of a deleted message whose reference is gone cannot be had any more.
func TestFileGone(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	hold := make(chan struct{})
	f.Mu.Lock()
	f.Hold["upload.getFile"] = hold
	f.Mu.Unlock()
	media := f.Document(71, []byte("gone"), 2)
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "file"), media))
	eventually(t, "a download", func() bool { return f.Count("upload.getFile") == 1 })
	f.Happen(p, 'd', 1, nil)
	f.Mu.Lock()
	f.Files[71].Reference = []byte("other")
	delete(f.Hold, "upload.getFile")
	f.Mu.Unlock()
	close(hold)
	expectEvents(t, s, 1000, "deleted u555#1 file [unavailableexpired]\n")
}

// The first start asks Telegram for as little as possible, at the real pace. A
// later one asks only about the channels that have changed.
func TestSlowStart(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	for id := int64(301); id <= 307; id++ {
		f.AddChannel(id, nil, p)
	}
	f.AddChannel(400, func(c *tg.Channel) { c.Left = true }, p) // still in the list, but left
	for id := 1; id <= 5; id++ {
		f.HappenIn(301, 'n', id, inChannel(301, id, "old"))
	}
	f.Channels[301].Changed = time.Time{} // long ago
	f.mustLogin(s, phone)
	forget := func() { f.Mu.Lock(); f.Calls = nil; f.Mu.Unlock() }
	forget()
	f.FailNext("messages.getDialogs", rpc(420, "FLOOD_WAIT_3"))
	real := func(v *Service) { v.timing = timing{} }
	r := start(t, f, s, real)
	ready(t, f, s, 1000)
	time.Sleep(4 * time.Second) // nothing may follow
	r.stop()
	// check returns the methods in the order of their first call.
	check := func() (order []string, count map[string]int) {
		f.Mu.Lock()
		defer f.Mu.Unlock()
		// A call that arrives late does not move the turn of the next one. So
		// the time since the first call counts, not the one since the last.
		due := map[string]time.Time{}
		count = map[string]int{}
		for i, c := range f.Calls {
			if c.Method == "help.getConfig" || c.Method == "users.getUsers" || c.Method == "help.getAppConfig" {
				continue
			}
			if strings.HasPrefix(c.Method, "stories.") { // at any time after the login
				count[c.Method]++
				continue
			}
			if before, ok := due[c.Method]; ok {
				want := pace(c.Method, time.Now())
				if c.Method == "messages.getDialogs" && count[c.Method] == 1 {
					want = 3 * time.Second // demanded
				}
				due[c.Method] = before.Add(want)
				if early := due[c.Method].Sub(c.At); early > 500*time.Millisecond {
					t.Errorf("call %d, %s, came %v too early", i, c.Method, early)
				}
			} else {
				order = append(order, c.Method)
				due[c.Method] = c.At
			}
			count[c.Method]++
		}
		return order, count
	}
	order, count := check()
	if got := strings.Join(order, " "); got != "updates.getState messages.getDialogs updates.getDifference" {
		t.Error(got)
	}
	// 1 refused, 3 pages, 1 for the archive; gotd may ask for one empty page.
	if count["updates.getState"] != 1 || count["messages.getDialogs"] > 6 || count["stories.getPeerStories"] != 1 || count["stories.getStoriesArchive"] != 1 {
		t.Error(count)
	}
	if list, _ := s.Channels(bg, 1000); len(list) != 7 || !slices.ContainsFunc(list, func(c store.Channel) bool { return c.ID == 301 && c.Pts == 105 }) {
		t.Error(list)
	}
	var old *wire.Message
	if err := s.Update(bg, func(t *store.Tx) (err error) {
		old, err = t.Current(1000, wire.Peer{Type: wire.Channel, ID: 301}, 5)
		return err
	}); err != nil || old != nil {
		t.Error("an old message was loaded", err)
	}

	for id := int64(302); id <= 305; id++ {
		f.HappenIn(id, 'n', 1, inChannel(id, 1, "new"))
	}
	forget()
	r = start(t, f, s, real)
	for id := int64(302); id <= 305; id++ {
		known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: id}, 1, "new")
	}
	time.Sleep(4 * time.Second) // nothing may follow
	r.stop()
	order, count = check()
	if got := strings.Join(order, " "); got != "updates.getDifference updates.getChannelDifference" || count["updates.getChannelDifference"] != 4 || count["stories.getPeerStories"] != 0 {
		t.Error(got, count)
	}
}

// A failure while the chats are listed for the first time: the position stays
// the first one, and the list starts again.
func TestListInterrupted(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	for id := int64(301); id <= 307; id++ {
		f.AddChannel(id, nil, p)
	}
	f.mustLogin(s, phone)
	pages := 0
	f.Before = func(method string) {
		if method != "messages.getDialogs" {
			return
		}
		if pages++; pages == 2 {
			f.FailNext(method, rpc(400, "SOMETHING"))
			f.Happen(p, 'n', 1, fromAlice(1, "meanwhile"))
			f.HappenIn(301, 'n', 1, inChannel(301, 1, "meanwhile"))
		}
	}
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	known(t, s, 1000, withAlice, 1, "meanwhile")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 301}, 1, "meanwhile")
	if list, _ := s.Channels(bg, 1000); len(list) != 7 || f.Count("updates.getState") != 1 {
		t.Error(list, f.Count("updates.getState"))
	}
}

// A huge file must not hold up small ones, and one that disappears goes first.
func TestPriority(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	r.stop()
	huge := f.Document(91, random(quickFile+2*partSize), 2)
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "huge"), huge))
	f.Happen(p, 'n', 2, withMedia(fromAlice(2, "small"), f.Document(92, []byte("small"), 2)))
	f.Happen(p, 'n', 3, withMedia(fromAlice(3, "once"), f.Photo(93, []byte("once"), 2, 5)))
	var mu sync.Mutex
	var order []int64
	hold := make(chan struct{})
	f.OnFile = func(id int64) {
		mu.Lock()
		defer mu.Unlock()
		if !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	f.Slow = map[int64]chan struct{}{91: hold}
	start(t, f, s, nil)
	for id, text := range []string{1: "huge", 2: "small", 3: "once"} {
		if id > 0 {
			known(t, s, 1000, withAlice, id, text)
		}
	}
	f.Happen(p, 'd', 2, nil)
	f.Happen(p, 'd', 3, nil)
	eventually(t, "two events while the huge file waits", func() bool { return len(events(t, s, 1000)) == 2 })
	close(hold)
	f.Happen(p, 'd', 1, nil)
	eventually(t, "the huge file", func() bool { return len(events(t, s, 1000)) == 3 })
	for _, e := range events(t, s, 1000) {
		if e.Message.Media.File.Status != wire.Available {
			t.Error(summary([]wire.Event{e}))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	t.Log("order of the first requests:", order)
}

// Everything that arrives is stored before the position moves. The database is
// closed at every point, and the server starts again.
func TestCrash(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	want := map[string]bool{}
	channel := wire.Peer{Type: wire.Channel, ID: 300}
	const rounds = 8
	for i := 1; i <= rounds; i++ {
		a, b, c := 10*i, 10*i+1, 10*i+2
		f.Happen(p, 'n', a, fromAlice(a, fmt.Sprint("deleted ", i)))
		f.Happen(p, 'n', b, fromAlice(b, fmt.Sprint("first ", i)))
		f.HappenIn(300, 'n', c, inChannel(300, c, fmt.Sprint("channel ", i)))
		known(t, s, 1000, withAlice, b, fmt.Sprint("first ", i))
		known(t, s, 1000, channel, c, fmt.Sprint("channel ", i))
		f.Happen(p, 'd', a, nil)
		f.Happen(p, 'e', b, editedAt(fromAlice(b, ""), 3000+i, fmt.Sprint("second ", i)))
		f.HappenIn(300, 'd', c, nil)
		time.Sleep(time.Duration(i*3) * time.Millisecond) // another point each time
		s.Close()                                         // from now on, nothing can be stored
		r.stop()
		s = openStore(t, filepath.Dir(s.TempDir()))
		r = start(t, f, s, nil)
		want[fmt.Sprintf("deleted u555#%d deleted %d", a, i)] = true
		want[fmt.Sprintf("edited u555#%d first %d", b, i)] = true
		want[fmt.Sprintf("deleted c300#%d channel %d", c, i)] = true
	}
	eventually(t, "all events", func() bool { return len(events(t, s, 1000)) >= len(want) })
	time.Sleep(300 * time.Millisecond)
	list := events(t, s, 1000)
	for _, e := range list {
		line := strings.TrimSpace(summary([]wire.Event{e}))
		if !want[line] {
			t.Errorf("unexpected or repeated: %s", line)
		}
		delete(want, line)
	}
	for line := range want {
		t.Errorf("missing: %s", line)
	}
}

// Only the messages cannot be stored, for example because of a full disk. The
// position must not move past them.
func TestMessagesCannotBeStored(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(s.TempDir()), "ayugram.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER broken BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END"); err != nil {
		t.Fatal(err)
	}
	f.Happen(p, 'n', 1, fromAlice(1, "one"))
	eventually(t, "a failure", func() bool { return strings.Contains(r.logs.String(), "disk full") })
	f.HappenIn(300, 'n', 1, inChannel(300, 1, "c-one"))
	f.Happen(p, 'n', 2, fromAlice(2, "two"))
	time.Sleep(500 * time.Millisecond)
	if _, err := db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	known(t, s, 1000, withAlice, 1, "one")
	known(t, s, 1000, withAlice, 2, "two")
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 1, "c-one")
	if len(events(t, s, 1000)) != 0 {
		t.Error("nothing was deleted or edited")
	}
}

// Nothing of the content or the login may appear in the log, not even when
// everything fails.
func TestQuietLog(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	f.FailNext("upload.getFile", rpc(400, "SOMETHING_ELSE"), rpc(500, "INTERNAL"))
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, secretText), f.Document(81, []byte("12345"), 2)))
	eventually(t, "two failed downloads", func() bool { return strings.Count(r.logs.String(), "a download failed") >= 2 })
	list, err := s.Sessions(bg)
	if err != nil || len(list) != 1 {
		t.Fatal(err, len(list))
	}
	var data struct{ Data struct{ AuthKey []byte } }
	if err := json.Unmarshal(list[0].Data, &data); err != nil || len(data.Data.AuthKey) != 256 {
		t.Fatal("the key is not where the test looks for it", err, len(data.Data.AuthKey))
	}
	for _, secret := range []string{"Alice", phone, fmt.Sprintf("%x", data.Data.AuthKey[:8])} {
		if strings.Contains(r.logs.String(), secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
}

func TestBot(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	m := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: bot}, Date: 2001, Message: "beep"}
	f.Happen(p, 'n', 1, m)
	if got := known(t, s, 1000, wire.Peer{Type: wire.User, ID: bot}, 1, "beep"); !got.Chat.Bot || !got.From.Bot {
		t.Errorf("%+v", got)
	}
	m = fromAlice(2, "inline")
	m.SetViaBotID(bot)
	f.Happen(p, 'n', 2, m)
	if got := known(t, s, 1000, withAlice, 2, "inline"); got.Chat.Bot || !got.ViaBot.Bot || got.ViaBot.Name != "Robot" {
		t.Errorf("%+v", got)
	}
}

func TestRich(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	m := fromAlice(1, "")
	m.SetRichMessage(tg.RichMessage{Part: true, Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextPlain{Text: "all of"}}}})
	f.Happen(p, 'n', 1, m)
	if got := known(t, s, 1000, withAlice, 1, "all of the long text"); !got.Rich {
		t.Errorf("%+v", got)
	}
}

// A frozen account still connects and receives messages, so the server has to
// ask, and to say it.
func TestFrozen(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, nil)
	ready(t, f, s, 1000)
	is := func(state, note string) func() bool {
		return func() bool {
			l, err := s.Accounts(bg)
			return err == nil && l[0].State == state && l[0].Note == note
		}
	}
	freeze := func(frozen bool) {
		f.Mu.Lock()
		defer f.Mu.Unlock()
		p.Frozen = frozen
		f.Push(p, &tg.UpdateConfig{})
	}
	freeze(true)
	eventually(t, "the account is shown as frozen", is(store.StateFrozen,
		"Telegram has frozen this account since 2023-11-14. It will be deleted on 2027-01-15 unless you appeal. Appeal here: https://t.me/spambot"))
	f.Happen(p, 'n', 1, fromAlice(1, "still recorded"))
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, "deleted u555#1 still recorded\n")
	freeze(false)
	eventually(t, "the account is fine again", is(store.StateOK, ""))
}

// oneConnection notices when a connection is opened before the one before is
// fully closed. Closing takes a while.
type oneConnection struct {
	mu          sync.Mutex
	open, total int
	overlaps    int
}

func (o *oneConnection) dial(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.open > 0 {
		o.overlaps++
	}
	o.open++
	o.total++
	return &slowConn{Conn: c, o: o}, nil
}

type slowConn struct {
	net.Conn
	o    *oneConnection
	once sync.Once
}

func (c *slowConn) Close() (err error) {
	c.once.Do(func() {
		time.Sleep(300 * time.Millisecond)
		err = c.Conn.Close()
		c.o.mu.Lock()
		c.o.open--
		c.o.mu.Unlock()
	})
	return err
}

// Telegram destroys a login that is used twice at the same time. So the old
// connection must be closed before the login is ended, and before a new login
// starts.
func TestOneConnection(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	o := &oneConnection{}
	start(t, f, s, func(v *Service) {
		v.Telegram.Resolver = dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate, Dial: o.dial})
	})
	ready(t, f, s, 1000)
	connections := func(n int) func() bool {
		return func() bool { o.mu.Lock(); defer o.mu.Unlock(); return o.total >= n && o.open == 1 }
	}

	// A new login replaces the old one.
	other := openStore(t, t.TempDir())
	f.mustLogin(other, phone)
	replacement, err := other.Sessions(bg)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.Sessions(bg)
	if err != nil {
		t.Fatal(err)
	}
	f.Forget()
	if err := s.Update(bg, func(t *store.Tx) error {
		return errors.Join(t.EndSession(old[0].ID, ""), t.PutSession(replacement[0]))
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a second connection", connections(2))
	eventually(t, "the news", func() bool { return f.Follows(1000) })
	f.Happen(p, 'n', 1, fromAlice(1, "after the change"))
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, "deleted u555#1 after the change\n")

	// Logging out uses the same login in a new connection.
	if err := s.Update(bg, func(t *store.Tx) error {
		found, err := t.RequestLogout(1000)
		if !found {
			return errors.New("not found")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the logout", func() bool { l, err := s.Sessions(bg); return err == nil && len(l) == 0 })
	if n := f.Count("auth.logOut"); n != 1 {
		t.Error("logged out", n, "times")
	}
	if l, _ := s.Accounts(bg); l[0].State != store.StateLoginRequired || l[0].Note != "You logged out." || l[0].LastSeq != 1 {
		t.Error(l)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.overlaps > 0 || o.total != 3 {
		t.Errorf("%d connections, %d of them opened too early", o.total, o.overlaps)
	}
}

// A login that ended meanwhile can be logged out too, and a failed logout is
// tried again.
func TestLogOutLost(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	f.Revoke(p)
	f.FailNext("auth.logOut", rpc(500, "INTERNAL"), rpc(401, "AUTH_KEY_UNREGISTERED"))
	if err := s.Update(bg, func(t *store.Tx) error { _, err := t.RequestLogout(1000); return err }); err != nil {
		t.Fatal(err)
	}
	start(t, f, s, nil)
	eventually(t, "the logout", func() bool { l, err := s.Sessions(bg); return err == nil && len(l) == 0 })
	if n := f.Count("auth.logOut"); n != 2 {
		t.Error("tried", n, "times")
	}
}
