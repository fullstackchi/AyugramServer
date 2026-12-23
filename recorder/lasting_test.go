package recorder

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"

	"ayugram-server/store"
	"ayugram-server/wire"
)

// These tests are about a server that runs for years.

func timedMessage(id int, text string, seconds int) *tg.Message {
	m := fromAlice(id, text)
	m.Date = int(time.Now().Unix())
	m.SetTTLPeriod(seconds)
	return m
}

// While the server is off, a message is edited, and then its timer runs out.
// The edit comes first, although Telegram lets the server wait for the news.
func TestTimerAfterNews(t *testing.T) {
	for _, channel := range []bool{false, true} {
		t.Run(map[bool]string{true: "channel", false: "private"}[channel], func(t *testing.T) {
			t.Parallel()
			f, p, s := setup(t)
			f.AddChannel(300, nil, p)
			f.mustLogin(s, phone)
			r := start(t, f, s, nil)
			ready(t, f, s, 1000)
			chat, name, method := withAlice, "u555", "updates.getDifference"
			change := func(kind byte, m *tg.Message) { f.Happen(p, kind, 1, m) }
			if channel {
				chat, name, method = wire.Peer{Type: wire.Channel, ID: 300}, "c300", channelDifference
				change = func(kind byte, m *tg.Message) {
					m.PeerID = &tg.PeerChannel{ChannelID: 300}
					f.HappenIn(300, kind, 1, m)
				}
			}
			m := timedMessage(1, "first", 3)
			change('n', m)
			known(t, s, 1000, chat, 1, "first")
			r.stop()
			change('e', editedAt(timedMessage(1, "", 3), 3000, "second"))
			time.Sleep(4 * time.Second)
			f.FailNext(method, rpc(420, "FLOOD_WAIT_2"))
			start(t, f, s, nil)
			expectEvents(t, s, 1000, "edited "+name+"#1 first\ndeleted "+name+"#1 second\n")
		})
	}
}

// The timer runs out in a channel about which Telegram reported nothing. The
// server would ask about it only hours later.
func TestTimerInQuietChannel(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.AddChannel(300, nil, p)
	f.AddChannel(301, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	m := timedMessage(1, "goes away", 3)
	m.PeerID = &tg.PeerChannel{ChannelID: 300}
	f.HappenIn(300, 'n', 1, m)
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 1, "goes away")
	time.Sleep(1100 * time.Millisecond) // so that Telegram does not report the channel again
	f.Happen(p, 'n', 1, fromAlice(1, "later"))
	known(t, s, 1000, withAlice, 1, "later")
	r.stop()
	time.Sleep(3 * time.Second)
	before := f.Count(channelDifference)
	start(t, f, s, nil)
	expectEvents(t, s, 1000, "deleted c300#1 goes away\n")
	time.Sleep(time.Second)
	if n := f.Count(channelDifference) - before; n != 1 {
		t.Errorf("asked %d times about channels", n)
	}
}

// A connection that fails again and again must not become a burst of logins.
func TestRestartDelayGrows(t *testing.T) {
	t.Parallel()
	f, _, s := setup(t)
	f.mustLogin(s, phone)
	for range 7 {
		f.FailNext("messages.getDialogs", rpc(400, "SOMETHING"))
	}
	start(t, f, s, nil)
	eventually(t, "seven tries", func() bool { return f.Count("messages.getDialogs") >= 7 })
	times := f.Times("messages.getDialogs")
	for i := range 6 {
		if gap, least := times[i+1].Sub(times[i]), 50*time.Millisecond<<i; gap < least {
			t.Errorf("try %d came %v after the one before, not %v", i+2, gap, least)
		}
	}
	ready(t, f, s, 1000)
}

// Only the table with the logins refuses to be written. gotd would connect
// again several times per second.
func TestLoginCannotBeStored(t *testing.T) {
	t.Parallel()
	f, _, s := setup(t)
	f.mustLogin(s, phone)
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(s.TempDir()), "ayugram.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER broken BEFORE UPDATE ON sessions BEGIN SELECT RAISE(ABORT, 'broken'); END"); err != nil {
		t.Fatal(err)
	}
	o := &oneConnection{}
	r := start(t, f, s, func(v *Service) {
		v.timing.restart = time.Second
		v.Telegram.Resolver = dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate, Dial: o.dial})
	})
	time.Sleep(6 * time.Second) // tries after 0, 1 and 3 seconds
	o.mu.Lock()
	n := o.total
	o.mu.Unlock()
	if n < 2 || n > 4 {
		t.Errorf("%d connections in 6 seconds", n)
	}
	if !strings.Contains(r.logs.String(), "storing the login failed") {
		t.Error("the log does not say why")
	}
	if _, err := db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	ready(t, f, s, 1000)
}

// Telegram may say very often that its configuration has changed.
func TestFreezeChecksAreRare(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, func(v *Service) { v.timing.recheck = time.Hour })
	ready(t, f, s, 1000)
	eventually(t, "the first check", func() bool { return f.Count("help.getAppConfig") > 0 })
	time.Sleep(300 * time.Millisecond)
	before := f.Count("help.getAppConfig")
	for range 10 {
		f.Mu.Lock()
		f.Push(p, &tg.UpdateConfig{})
		f.Mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if n := f.Count("help.getAppConfig") - before; n != 1 {
		t.Errorf("%d more checks", n)
	}
}

// A file that does not fit on the disk must not hold up a smaller one.
func TestFileDoesNotFit(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, func(v *Service) { v.Limits.File = 1 << 60 })
	ready(t, f, s, 1000)
	giant := f.Document(71, []byte("x"), 2)
	giant.Document.(*tg.Document).Size = 1 << 50
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "giant"), giant))
	eventually(t, "a line in the log", func() bool { return strings.Contains(r.logs.String(), "do not fit on the disk") })
	f.Happen(p, 'n', 2, withMedia(fromAlice(2, "large"), f.Document(72, random(quickFile+5), 2)))
	f.Happen(p, 'd', 2, nil)
	expectEvents(t, s, 1000, "deleted u555#2 large [available]\n")
	list, err := s.Sources(bg, 1000, time.Now().Add(time.Hour).Unix(), 1<<60, 10)
	if err != nil || len(list) != 1 || list[0].Attempts != 0 {
		t.Error("the giant file should wait:", list, err)
	}
}

func TestFullDiskStopsDownloads(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	r := start(t, f, s, func(v *Service) { v.Limits.MinFree = 1 << 60 })
	ready(t, f, s, 1000)
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "a file"), f.Document(71, []byte("x"), 2)))
	eventually(t, "a line in the log", func() bool { return strings.Contains(r.logs.String(), "the disk is almost full") })
	time.Sleep(300 * time.Millisecond)
	if n := f.Count("upload.getFile"); n != 0 {
		t.Errorf("%d parts were requested", n)
	}
	if n := strings.Count(r.logs.String(), "the disk is getting full"); n != 1 {
		t.Errorf("%d early warnings", n)
	}
}

// A file can become complete between the look at the queue and the start of the
// download. It is not requested again.
func TestFinishedMeanwhile(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	var v *Service
	start(t, f, s, func(service *Service) { v = service })
	ready(t, f, s, 1000)
	v.busy.mu.Lock() // the workers see the queue, but cannot start
	unlock := sync.OnceFunc(v.busy.mu.Unlock)
	defer unlock()
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "a file"), f.Document(71, []byte("x"), 2)))
	var list []store.Source
	eventually(t, "the file waits", func() bool {
		list, _ = s.Sources(bg, 1000, time.Now().Unix(), 1<<30, 1)
		return len(list) == 1
	})
	time.Sleep(time.Second)
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddFile(bg, path, list[0].Media); err != nil {
		t.Fatal(err)
	}
	unlock()
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, "deleted u555#1 a file [available]\n")
	time.Sleep(time.Second)
	if n := f.Count("upload.getFile"); n != 0 {
		t.Errorf("%d requests for a file that is complete", n)
	}
}

// Telegram cannot deliver a file for a long time. It is not given up.
func TestLongOutageOfFiles(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	f.mustLogin(s, phone)
	start(t, f, s, func(v *Service) { v.timing.retry = time.Millisecond })
	ready(t, f, s, 1000)
	for range maxAttempts + 2 {
		f.FailNext("upload.getFile", rpc(500, "INTERNAL"))
	}
	f.Happen(p, 'n', 1, withMedia(fromAlice(1, "patience"), f.Document(71, []byte("x"), 2)))
	f.Happen(p, 'd', 1, nil)
	expectEvents(t, s, 1000, "deleted u555#1 patience [available]\n")
}

// The newest messages of a channel come only once. A database that is busy for
// a moment must not lose them.
func TestGapIsStoredLater(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	c := f.AddChannel(300, nil, p)
	f.mustLogin(s, phone)
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	r.stop()
	f.HappenIn(300, 'n', 9, inChannel(300, 9, "nine"))
	f.Mu.Lock()
	c.TooLong = true
	f.Mu.Unlock()
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(s.TempDir()), "ayugram.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER broken BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'broken'); END"); err != nil {
		t.Fatal(err)
	}
	r = start(t, f, s, nil)
	eventually(t, "a failure", func() bool {
		return strings.Contains(r.logs.String(), "storing the newest messages of a channel failed")
	})
	if _, err := db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	known(t, s, 1000, wire.Peer{Type: wire.Channel, ID: 300}, 9, "nine")
}
