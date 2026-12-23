package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"ayugram-server/wire"
)

var bg = context.Background()

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Clearing a huge chat must let other writers in between, and a stop in the
// middle must lose nothing when Telegram's update is repeated.
func TestClearHugeChat(t *testing.T) {
	const n = 3000
	s := open(t)
	var save, clear []func(*Tx) error
	for id := 1; id <= n; id++ {
		save = append(save, func(tx *Tx) error { return tx.Save(me, message(id, "x", 0), false, 1) })
		clear = append(clear, func(tx *Tx) error { return tx.Delete(me, 0, []int{id}, 2) })
	}
	check(t, s.Batch(bg, save))

	ctx, stop := context.WithCancel(bg)
	broken := slices.Clone(clear)
	broken[n/2] = func(*Tx) error { stop(); return ctx.Err() }
	if err := s.Batch(ctx, broken); err == nil {
		t.Fatal("not stopped")
	}
	accounts, _ := s.Accounts(bg)
	if got := accounts[0].LastSeq; got != n/2 {
		t.Errorf("%d events before the crash, want %d", got, n/2)
	}

	done := make(chan error)
	go func() { done <- s.Batch(bg, clear) }()
	var longest time.Duration
	writes := 0
	for running := true; running; writes++ {
		begin := time.Now()
		check(t, s.Update(bg, func(tx *Tx) error { return tx.PutAccount(7, fmt.Sprint(writes), StateOK) }))
		longest = max(longest, time.Since(begin))
		select {
		case err := <-done:
			check(t, err)
			running = false
		default:
		}
	}
	t.Logf("%d other writes, the longest took %v", writes, longest)
	if writes < 5 || longest > time.Second {
		t.Errorf("%d other writes, the longest took %v", writes, longest)
	}
	seen := map[int]bool{}
	a := accounts[0]
	for after, id := int64(0), ""; ; {
		p, err := s.Events(bg, me, a.LogID, after, id, 200)
		check(t, err)
		if len(p.Events) == 0 {
			break
		}
		for _, raw := range p.Events {
			e := decode(t, raw)
			if seen[e.Message.ID] {
				t.Fatal("twice:", e.Message.ID)
			}
			seen[e.Message.ID], after, id = true, e.Seq, e.EventID
		}
	}
	if len(seen) != n {
		t.Errorf("%d messages in the log, want %d", len(seen), n)
	}
}

func TestExpiry(t *testing.T) {
	s := open(t)
	channel := wire.Peer{Type: wire.Channel, ID: 9}
	inChannel := message(1, "channel", 0)
	inChannel.Chat = channel
	update(t, s, func(tx *Tx) error {
		return errors.Join(
			tx.Save(me, message(1, "first", 0), false, 1), tx.SetExpiry(me, wire.Peer{Type: wire.User, ID: 5}, 1, 100),
			tx.Save(me, inChannel, false, 1), tx.SetExpiry(me, channel, 1, 90),
			tx.Save(me, message(2, "later", 0), false, 1), tx.SetExpiry(me, wire.Peer{Type: wire.User, ID: 5}, 2, 200),
			tx.Save(me, message(3, "deleted before", 0), false, 1), tx.SetExpiry(me, wire.Peer{Type: wire.User, ID: 5}, 3, 80),
			tx.Delete(me, 0, []int{3}, 70),
			tx.Save(me, message(4, "timer removed", 0), false, 1), tx.SetExpiry(me, wire.Peer{Type: wire.User, ID: 5}, 4, 80),
			tx.SetExpiry(me, wire.Peer{Type: wire.User, ID: 5}, 4, 0),
		)
	})
	got := ""
	for last := (Expired{}); ; {
		list, err := s.Expired(bg, me, 100, last, 1)
		check(t, err)
		if len(list) == 0 {
			break
		}
		last = list[0]
		got += fmt.Sprintf("channel %d: %d at %d. ", last.Channel, last.ID, last.At)
	}
	if got != "channel 9: 1 at 90. channel 0: 1 at 100. " {
		t.Error(got)
	}
}

func source(key string, msgID int, size int64) Source {
	return Source{Media: key, Chat: wire.Peer{Type: wire.User, ID: 5}, MsgID: msgID, Size: size, DC: 2, Location: []byte("loc")}
}

func queue(t *testing.T, s *Store, account, now, maxSize int64) string {
	t.Helper()
	list, err := s.Sources(bg, account, now, maxSize, 10)
	check(t, err)
	var out string
	for _, v := range list {
		out += fmt.Sprintf("%s/%d ", v.Media, v.MsgID)
	}
	return out
}

func TestQueue(t *testing.T) {
	s := open(t)
	withFile := func(id int, media int64) wire.Message {
		m := message(id, "m", 0)
		m.Media = photo(media)
		return m
	}
	update(t, s, func(tx *Tx) error {
		once := source("p13", 4, 1<<31)
		once.Urgent = true
		return errors.Join(
			tx.PutAccount(other, "Other", StateOK),
			tx.Save(me, withFile(1, 11), false, 1), tx.AddSource(me, source("p11", 1, 5000)),
			tx.Save(me, withFile(2, 12), false, 1), tx.AddSource(me, source("p12", 2, 100)),
			tx.Save(me, withFile(3, 11), false, 1), tx.AddSource(me, source("p11", 3, 5000)),
			tx.Save(me, withFile(4, 13), false, 1), tx.AddSource(me, once),
			tx.Save(other, withFile(1, 11), false, 1), tx.AddSource(other, source("p11", 1, 5000)),
			tx.AddSource(me, source("p99", 9, 1)), // nobody wants it
		)
	})
	expect(t, queue(t, s, me, 1, 1<<40), "p13/4 p12/2 p11/1 p11/3 ")
	expect(t, queue(t, s, me, 1, 1000), "p13/4 p12/2 ") // the size limit does not hold up urgent files

	// A deleted message goes before others, but not before urgent files.
	update(t, s, func(tx *Tx) error { return tx.Delete(me, 0, []int{1}, 50) })
	expect(t, queue(t, s, me, 1, 1<<40), "p13/4 p11/1 p11/3 p12/2 ")

	update(t, s, func(tx *Tx) error { return tx.Postpone(me, "p11", 60, 1, 0) })
	expect(t, queue(t, s, me, 59, 1<<40), "p13/4 p12/2 ")
	expect(t, queue(t, s, other, 59, 1<<40), "p11/1 ")

	// The file is given up only after its last source.
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.DropSource(me, source("p11", 1, 0), wire.ReasonExpired), tx.DropSources(me, "p11", wire.ReasonFailed))
	})
	if l := events(t, s, me); len(l) != 0 {
		t.Fatal("too early:", summary(l))
	}
	update(t, s, func(tx *Tx) error { return tx.DropSource(other, source("p11", 1, 0), wire.ReasonExpired) })
	expect(t, summary(events(t, s, me)), `deleted@50 1 "m" [0-0] unavailableexpired`)

	// Wanted again by a new message, and stored.
	sha := addFile(t, s, "content")
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, withFile(5, 11), false, 1), tx.AddSource(me, source("p11", 5, 5000)),
			tx.Delete(me, 0, []int{5}, 51), tx.MediaStored("p11", sha))
	})
	if l := events(t, s, me); len(l) != 2 || l[1].Message.Media.File.SHA256 != sha {
		t.Error(summary(l))
	}
	expect(t, queue(t, s, me, 99, 1<<40), "p13/4 p12/2 ")
}

func TestRetention(t *testing.T) {
	const now, day = 100 * 86400, 86400
	s := open(t)
	size := map[string]string{}
	sha := map[string]string{}
	add := func(id int, name string, bytes int, post bool, day int64) {
		t.Helper()
		size[name] = name + string(make([]byte, bytes-len(name)))
		sha[name] = addFile(t, s, size[name])
		m := message(id, name, 0)
		m.Media, m.Post = photo(int64(id)), post
		if post {
			m.Chat = wire.Peer{Type: wire.Channel, ID: 9}
		}
		update(t, s, func(tx *Tx) error {
			_, err := tx.exec("UPDATE files SET used = 0 WHERE sha256 = ?", sha[name])
			return errors.Join(err, tx.Save(me, m, false, day*86400), tx.MediaStored(MediaKey(m.Media), sha[name]))
		})
		update(t, s, func(tx *Tx) error { // as if it had been stored on that day
			_, err := tx.exec("UPDATE files SET used = ? WHERE sha256 = ?", day*86400, sha[name])
			return err
		})
	}
	left := func() (out string) {
		for _, name := range []string{"ancient", "deleted", "oldphoto", "oldpost", "newpost", "large", "photo", "both"} {
			_, err := os.Stat(s.filePath(sha[name]))
			var rows int
			check(t, s.r.QueryRow("SELECT count(*) FROM files WHERE sha256 = ?", sha[name]).Scan(&rows))
			if (err == nil) != (rows == 1) {
				t.Errorf("%s: %d rows, %v", name, rows, err)
			}
			if rows == 1 {
				out += name + " "
			}
		}
		return out
	}
	add(1, "ancient", 100, false, 60)
	add(2, "deleted", 100, false, 60)
	add(3, "oldphoto", 100, false, 80)
	add(4, "oldpost", 100, true, 85)
	add(5, "newpost", 100, true, 99)
	add(6, "large", 600, false, 98)
	add(7, "photo", 100, false, 90)
	add(8, "both", 100, true, 82)
	private := message(9, "the same file in a private chat", 0)
	private.Media = photo(8)
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, private, false, 82*day), tx.Delete(me, 0, []int{2}, 5))
	})
	for _, step := range []struct {
		budget int64
		want   string
	}{
		{1 << 40, "deleted oldphoto oldpost newpost large photo both "},
		{1000, "deleted oldphoto newpost large photo both "},
		{900, "deleted oldphoto large photo both "},
		{899, "deleted oldphoto photo both "},
		{250, "deleted photo both "},
		{0, "deleted "},
	} {
		check(t, s.Clean(bg, now-30*day, step.budget, 500))
		expect(t, left(), step.want)
	}

	// The message still exists in Telegram: an edit fetches the file again, for
	// the old version too.
	edited := message(7, "new caption", 500)
	edited.Media = photo(7)
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, edited, false, now), tx.AddSource(me, source("p7", 7, 100)))
	})
	expect(t, queue(t, s, me, now, 1<<40), "p7/7 ")
	if l := events(t, s, me); len(l) != 1 {
		t.Error("published without waiting for the file:", summary(l))
	}
	again := addFile(t, s, size["photo"])
	update(t, s, func(tx *Tx) error { return errors.Join(tx.MediaStored("p7", again), tx.Delete(me, 0, []int{1}, 6)) })
	expect(t, summary(events(t, s, me)), `deleted@5 2 "deleted" [0-0] available
edited@500 7 "photo" [0-0] available
deleted@6 1 "ancient" [0-0] unavailablenot_kept`)
	check(t, s.Clean(bg, now, 0, 500)) // published files stay
	expect(t, left(), "deleted photo ")
}

// A file of an event that still waits for another file is not dropped.
func TestCleanSparesPendingEvents(t *testing.T) {
	s := open(t)
	m := message(1, "rich", 0)
	m.Rich, m.Attachments = true, []*wire.Media{photo(1), photo(2)}
	first, second := addFile(t, s, "first"), addFile(t, s, "second")
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, m, false, 1), tx.MediaStored("p1", first), tx.Delete(me, 0, []int{1}, 2))
	})
	check(t, s.Clean(bg, time.Now().Unix()+10, 0, 500))
	second = addFile(t, s, "second")
	update(t, s, func(tx *Tx) error { return tx.MediaStored("p2", second) })
	expect(t, summary(events(t, s, me)), `deleted@2 1 "rich" [0-0] available available`)
}

func TestSweep(t *testing.T) {
	s := open(t)
	kept := addFile(t, s, "kept")
	orphan := filepath.Join(filepath.Dir(s.filePath(kept)), "0000")
	m := message(1, "large", 0)
	m.Media = photo(1)
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, m, false, 1), tx.AddSource(me, source("p1", 1, 9)), tx.SetDone("p1", 4))
	})
	for _, p := range []string{orphan, filepath.Join(s.TempDir(), "p1"), filepath.Join(s.TempDir(), "p2")} {
		check(t, os.WriteFile(p, []byte("data"), 0o600))
	}
	check(t, errors.Join(s.SweepParts(bg), s.Sweep(bg)))
	for path, want := range map[string]bool{
		s.filePath(kept): true, orphan: false,
		filepath.Join(s.TempDir(), "p1"): true, filepath.Join(s.TempDir(), "p2"): false,
	} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestSessions(t *testing.T) {
	s := open(t)
	put := func(data string) Session {
		update(t, s, func(tx *Tx) error {
			return tx.PutSession(Session{Account: me, APIID: len(data), APIHash: data, Data: []byte(data)})
		})
		l, err := s.Sessions(bg)
		check(t, err)
		if len(l) != 1 || !bytes.Equal(l[0].Data, []byte(data)) {
			t.Fatal(l)
		}
		return l[0]
	}
	old := put("one")
	err := s.Update(bg, func(tx *Tx) error { return tx.PutSession(Session{Account: me, Data: []byte("second")}) })
	if !errors.Is(err, ErrConnected) {
		t.Fatal("a working login was replaced:", err)
	}
	update(t, s, func(tx *Tx) error { return tx.EndSession(old.ID, "gone") })
	if id, hash, err := s.LastAPI(bg); id != 3 || hash != "one" || err != nil {
		t.Error(id, hash, err)
	}
	now := put("three")
	// What the old login still does must not touch the new one.
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.SetSessionData(old.ID, []byte("late")), tx.EndSession(old.ID, ""))
	})
	if l, _ := s.Sessions(bg); len(l) != 1 || string(l[0].Data) != "three" || l[0].Logout {
		t.Error(l)
	}
	update(t, s, func(tx *Tx) error {
		if found, err := tx.RequestLogout(me); !found || err != nil {
			t.Error("no login to end:", err)
		}
		if found, err := tx.RequestLogout(other); found || err != nil {
			t.Error("a login of nobody:", err)
		}
		return errors.Join(tx.EndSession(now.ID, "why"), tx.SetSessionData(now.ID, []byte("late")))
	})
	l, _ := s.Sessions(bg)
	a, _ := s.Accounts(bg)
	if len(l) != 0 || a[0].State != StateLoginRequired || a[0].Note != "why" {
		t.Error(l, a)
	}
}

func TestPeersKeepWhatIsKnown(t *testing.T) {
	s := open(t)
	p := wire.Peer{Type: wire.User, ID: 5}
	update(t, s, func(tx *Tx) error {
		return errors.Join(
			tx.PutPeer(me, Peer{Peer: wire.Peer{Type: wire.User, ID: 5, Name: "Alice", Username: "alice", Bot: true}, AccessHash: 77}),
			tx.PutPeer(me, Peer{Peer: p}),
			tx.PutPeer(me, Peer{Peer: wire.Peer{Type: wire.User, ID: 5, Name: "Alice B", Bot: true}}),
			tx.PutPeer(me, Peer{Peer: p}))
	})
	if v, err := s.Peer(bg, me, p); err != nil || v.AccessHash != 77 || v.Name != "Alice B" || v.Username != "" || !v.Bot {
		t.Error(v, err)
	}
	if v, err := s.Peer(bg, other, p); err != nil || v.AccessHash != 0 || v.Name != "" || v.ID != 5 {
		t.Error("another account:", v, err)
	}
}

// The service and "login" may be started at the same moment, for the first time.
func TestOpenTogether(t *testing.T) {
	for range 10 {
		dir := t.TempDir()
		errs := make(chan error)
		for range 8 {
			go func() {
				s, err := Open(dir)
				if err == nil {
					_, err = s.Accounts(context.Background())
					err = errors.Join(err, s.Close())
				}
				errs <- err
			}()
		}
		for range 8 {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
	}
}

// The first version of the program wrote version 1 of the database.
func TestUpgrade(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "ayugram.db"))
	check(t, err)
	_, err = db.Exec(migrations[0] + "PRAGMA user_version = 1; INSERT INTO accounts (user_id, name, state, log_id) VALUES (1000, 'Me', 'ok', 'log')")
	check(t, errors.Join(err, db.Close()))
	s, err := Open(dir)
	check(t, err)
	defer s.Close()
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, message(1, "x", 0), false, 1), tx.Delete(me, 0, []int{1}, 2))
	})
	if l := events(t, s, me); len(l) != 1 {
		t.Error(summary(l))
	}
}

func TestLock(t *testing.T) {
	s := open(t)
	unlock, err := s.Lock()
	check(t, err)
	if _, err := s.Lock(); !errors.Is(err, ErrInUse) {
		t.Fatal("locked twice:", err)
	}
	unlock()
	unlock, err = s.Lock()
	check(t, err)
	unlock()
}

// Clean runs right after a download is finished. An event waits for the file.
func TestCleanAfterDownload(t *testing.T) {
	s := open(t)
	m := message(1, "with a photo", 0)
	m.Media = photo(7)
	update(t, s, func(tx *Tx) error { return errors.Join(tx.Save(me, m, false, 1), tx.Delete(me, 0, []int{1}, 5)) })
	path := filepath.Join(s.TempDir(), "p7")
	check(t, os.WriteFile(path, []byte("photo content"), 0o600))
	sha, err := s.AddFile(bg, path, "p7")
	check(t, err)
	check(t, s.Clean(bg, time.Now().Unix()+10, 0, 50<<20))
	expect(t, summary(events(t, s, me)), `deleted@5 1 "with a photo" [0-0] available`)
	f, _, err := s.OpenFile(bg, sha)
	check(t, err)
	f.Close()

	// An event takes the file after Clean has chosen it.
	m = message(2, "with a video", 0)
	m.Media = photo(8)
	update(t, s, func(tx *Tx) error { return tx.Save(me, m, false, 1) })
	check(t, os.WriteFile(path, []byte("video content"), 0o600))
	sha, err = s.AddFile(bg, path, "p8")
	check(t, err)
	update(t, s, func(tx *Tx) error { return tx.Delete(me, 0, []int{2}, 6) })
	check(t, s.dropFiles(bg, []string{sha}))
	if f, _, err = s.OpenFile(bg, sha); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// After the time limit the event is published, and the file is still wanted.
func TestLateFile(t *testing.T) {
	s := open(t)
	m := message(1, "with a photo", 0)
	m.Media = photo(7)
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, m, false, 1), tx.AddSource(me, source("p7", 1, 10)), tx.Delete(me, 0, []int{1}, 5))
	})
	check(t, s.AddWait(bg, me, maxWait))
	expect(t, summary(events(t, s, me)), `deleted@5 1 "with a photo" [0-0] unavailablefailed`)
	expect(t, queue(t, s, me, 1, 1<<40), "p7/1 ")
	addFile(t, s, "late", "p7")
	m.ID = 2 // the same photo, forwarded
	update(t, s, func(tx *Tx) error { return errors.Join(tx.Save(me, m, false, 1), tx.Delete(me, 0, []int{2}, 6)) })
	if l := events(t, s, me); len(l) != 2 || l[1].Message.Media.File.Status != wire.Available {
		t.Error(summary(l))
	}
}

// A power failure must not lose what was reported as stored.
func TestFullySynchronous(t *testing.T) {
	s := open(t)
	var mode int
	check(t, s.w.QueryRow("PRAGMA synchronous").Scan(&mode))
	if mode != 2 {
		t.Error("synchronous =", mode)
	}
	size, err := s.Size()
	check(t, err)
	if size < 4096 {
		t.Error("the size of the database is", size)
	}
}

func TestRemoveAccountCompletely(t *testing.T) {
	s := open(t)
	update(t, s, func(tx *Tx) error { return tx.PutWait(me, "something", time.Now().Add(time.Hour)) })
	update(t, s, func(tx *Tx) error { return tx.RemoveAccount(me) })
	if w, err := s.Waits(bg, me); err != nil || len(w) != 0 {
		t.Error(w, err)
	}
}

// The clock was years ahead when a wait was stored, and is right again now.
func TestWaitIsNeverLonger(t *testing.T) {
	s := open(t)
	update(t, s, func(tx *Tx) error {
		if err := tx.PutWait(me, "something", time.Now().Add(10*time.Minute)); err != nil {
			return err
		}
		_, err := tx.exec("UPDATE waits SET until = until + 100000000")
		return err
	})
	w, err := s.Waits(bg, me)
	if d := time.Until(w["something"]); err != nil || d < 9*time.Minute || d > 10*time.Minute+2*time.Second {
		t.Error(d, err)
	}
}

// The same message arrives again while its download waits for a new try.
func TestSourceKeepsItsPause(t *testing.T) {
	s := open(t)
	m := message(1, "x", 0)
	m.Media = photo(11)
	source := Source{Media: "p11", Chat: m.Chat, MsgID: 1, Size: 5, DC: 2, Location: []byte("a")}
	due := func() int {
		list, err := s.Sources(bg, me, 50, 100, 10)
		check(t, err)
		return len(list)
	}
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, m, false, 1), tx.AddSource(me, source), tx.Postpone(me, "p11", 60, 1, 0), tx.AddSource(me, source))
	})
	if due() != 0 {
		t.Error("tried again too early")
	}
	source.Location = []byte("b")
	update(t, s, func(tx *Tx) error { return tx.AddSource(me, source) })
	if due() != 1 {
		t.Error("not tried with the new location")
	}
}
