package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ayugram-server/wire"
)

const me, other = 1000, 2000

func open(t *testing.T) *Store {
	t.Helper()
	// The name checks that the path is escaped for SQLite.
	s, err := Open(filepath.Join(t.TempDir(), "data #1 %41&x"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	update(t, s, func(tx *Tx) error { return tx.PutAccount(me, "Me", StateOK) })
	return s
}

func update(t *testing.T, s *Store, fn func(*Tx) error) {
	t.Helper()
	if err := s.Update(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func events(t *testing.T, s *Store, account int64) []wire.Event {
	t.Helper()
	accounts, err := s.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		if a.UserID != account {
			continue
		}
		p, err := s.Events(context.Background(), account, a.LogID, 0, "", 200)
		if err != nil {
			t.Fatal(err)
		}
		list := []wire.Event{}
		for _, raw := range p.Events {
			list = append(list, decode(t, raw))
		}
		return list
	}
	t.Fatal("no account")
	return nil
}

func decode(t *testing.T, raw json.RawMessage) (e wire.Event) {
	t.Helper()
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func message(id int, text string, edited int64) wire.Message {
	alice := wire.Peer{Type: wire.User, ID: 5, Name: "Alice"}
	return wire.Message{Chat: alice, From: alice, ID: id, Date: 50, Text: text, EditDate: edited}
}

func photo(id int64) *wire.Media {
	return &wire.Media{Type: "photo", ID: id, File: &wire.File{MimeType: "image/jpeg"}}
}

func addFile(t *testing.T, s *Store, content string, media ...string) string {
	t.Helper()
	path := filepath.Join(s.TempDir(), "download")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, err := s.AddFile(context.Background(), path, media...)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// summary shows what matters of each event in one line.
func summary(list []wire.Event) string {
	var out []string
	for _, e := range list {
		m := e.Message
		line := fmt.Sprintf("%s@%d %d %q [%d-%d]", e.Type, e.DeletedAt+e.ReplacedAt, m.ID, m.Text, m.EditDate, m.LastEditDate)
		for _, f := range m.Files() {
			line += " " + f.File.Status + f.File.Reason
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func expect(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestVersions(t *testing.T) {
	s := open(t)
	update(t, s, func(tx *Tx) error {
		return errors.Join(
			// Case 21: a reaction moves only last_edit_date.
			tx.Save(me, message(1, "A", 0), false, 1),
			tx.Save(me, message(1, "A", 100), true, 1),
			tx.Save(me, message(1, "B", 200), false, 1),
			tx.Save(me, message(1, "B", 200), false, 1), // repeated
			tx.Save(me, message(1, "A", 0), false, 1),   // repeated older state
			tx.Save(me, message(1, "A", 300), false, 1),
			tx.Delete(me, 0, []int{1, 99}, 400),
			tx.Delete(me, 0, []int{1}, 500),
			tx.Save(me, message(1, "Z", 600), false, 1),
			// First seen with an edit date, once open and once hidden.
			tx.Save(me, message(2, "C", 70), false, 1),
			tx.Save(me, message(3, "D", 80), true, 1),
			tx.Delete(me, 0, []int{2, 3}, 700),
		)
	})
	expect(t, summary(events(t, s, me)), `edited@200 1 "A" [0-100]
edited@300 1 "B" [200-200]
deleted@400 1 "A" [300-300]
deleted@700 2 "C" [70-70]
deleted@700 3 "D" [0-80]`)
}

func TestSameIDsStayApart(t *testing.T) {
	s := open(t)
	channel := message(1, "channel", 0)
	channel.Chat = wire.Peer{Type: wire.Channel, ID: 5}
	channel2 := channel
	channel2.Chat.ID = 6
	only := channel
	only.ID = 2
	update(t, s, func(tx *Tx) error {
		return errors.Join(
			tx.PutAccount(other, "Other", StateOK),
			tx.Save(me, message(1, "private", 0), false, 1),
			tx.Save(me, channel, false, 1),
			tx.Save(me, channel2, false, 1),
			tx.Save(me, only, false, 1),
			tx.Save(other, message(1, "other account", 0), false, 1),
			tx.Delete(me, 0, []int{1, 2}, 10), // 2 exists only in a channel
			tx.Delete(me, 6, []int{1}, 11),
		)
	})
	expect(t, summary(events(t, s, me)), "deleted@10 1 \"private\" [0-0]\ndeleted@11 1 \"channel\" [0-0]")
	expect(t, summary(events(t, s, other)), "")

	update(t, s, func(tx *Tx) error { return tx.RemoveAccount(me) })
	update(t, s, func(tx *Tx) error { return tx.Delete(other, 0, []int{1}, 12) })
	expect(t, summary(events(t, s, other)), `deleted@12 1 "other account" [0-0]`)
}

// Case 22.
func TestFilesHoldUpOnlyTheirMessage(t *testing.T) {
	s := open(t)
	slow, shared, large := message(1, "slow", 0), message(2, "shared", 0), message(4, "large", 0)
	slow.Media, shared.Media, large.Media = photo(10), photo(11), photo(12)
	large.Media.File.Status, large.Media.File.Reason = wire.Unavailable, wire.ReasonTooLarge
	edited := slow
	edited.Text, edited.EditDate = "slow 2", 100
	update(t, s, func(tx *Tx) error {
		return errors.Join(
			tx.Save(me, slow, false, 1),
			tx.Save(me, shared, false, 1),
			tx.Save(me, message(3, "text", 0), false, 1),
			tx.Save(me, large, false, 1),
			tx.Save(me, edited, false, 1),
			tx.Delete(me, 0, []int{1, 2, 3, 4}, 200),
		)
	})
	got := `deleted@200 3 "text" [0-0]
deleted@200 4 "large" [0-0] unavailabletoo_large`
	expect(t, summary(events(t, s, me)), got)

	sha := addFile(t, s, "picture")
	if _, _, err := s.OpenFile(context.Background(), sha); !errors.Is(err, ErrUnknownFile) {
		t.Error("unpublished file is served:", err)
	}
	update(t, s, func(tx *Tx) error { return tx.MediaStored("p11", sha) })
	got += "\ndeleted@200 2 \"shared\" [0-0] available"
	expect(t, summary(events(t, s, me)), got)
	f, size, err := s.OpenFile(context.Background(), sha)
	if err != nil || size != 7 {
		t.Fatal(size, err)
	}
	content, _ := io.ReadAll(f)
	f.Close()
	if string(content) != "picture" {
		t.Errorf("content %q", content)
	}

	if err := s.AddWait(context.Background(), me, maxWait-1); err != nil {
		t.Fatal(err)
	}
	expect(t, summary(events(t, s, me)), got)
	if err := s.AddWait(context.Background(), me, 1); err != nil {
		t.Fatal(err)
	}
	expect(t, summary(events(t, s, me)), got+`
edited@100 1 "slow" [0-0] unavailablefailed
deleted@200 1 "slow 2" [100-100] unavailablefailed`)

	// A late failure must not take away a file that exists.
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.MediaUnavailable("p11", wire.ReasonFailed), tx.Save(me, func() wire.Message { m := shared; m.ID = 5; return m }(), false, 1), tx.Delete(me, 0, []int{5}, 300))
	})
	if l := events(t, s, me); l[len(l)-1].Message.Media.File.Status != wire.Available {
		t.Error("the stored file was lost")
	}
}

func TestSelfDestruct(t *testing.T) {
	s := open(t)
	m := message(1, "once", 0)
	m.Media = photo(10)
	m.Media.TTLSeconds = 1<<31 - 1
	gone := message(1, "once", 0)
	gone.Media = &wire.Media{Type: "photo", TTLSeconds: 1<<31 - 1, File: &wire.File{MimeType: "image/jpeg", Status: wire.Unavailable, Reason: wire.ReasonExpired}}
	normal := message(2, "voice", 0)
	normal.Media = photo(11)
	sha := addFile(t, s, "secret")
	update(t, s, func(tx *Tx) error {
		return errors.Join(
			tx.Save(me, m, false, 1),
			tx.Save(me, normal, false, 1),
			tx.MediaStored("p10", sha),
			tx.Destroy(me, 0, 1, 100),
			tx.Destroy(me, 0, 1, 101),
			tx.Destroy(me, 0, 2, 101), // opened, but not self-destructing
			tx.Save(me, gone, false, 1),
			tx.Delete(me, 0, []int{1}, 200),
		)
	})
	expect(t, summary(events(t, s, me)), `edited@100 1 "once" [0-0] available
deleted@200 1 "once" [100-100] unavailableexpired`)
}

// Case 8, and guarantee 1 of the protocol under parallel writers.
func TestReadersNeverSkip(t *testing.T) {
	s := open(t)
	const writers, each = 8, 40
	accounts, _ := s.Accounts(context.Background())
	logID := accounts[0].LogID
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				id := w*1000 + i + 1
				if err := s.Update(context.Background(), func(tx *Tx) error {
					return errors.Join(tx.Save(me, message(id, "x", 0), false, 1), tx.Delete(me, 0, []int{id}, 2))
				}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	var after int64
	afterID := ""
	for after < writers*each && !t.Failed() {
		changed := s.Changed(me)
		p, err := s.Events(context.Background(), me, logID, after, afterID, 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Events) == 0 {
			<-changed
		}
		for _, raw := range p.Events {
			var e wire.Event
			json.Unmarshal(raw, &e)
			if e.Seq != after+1 {
				t.Fatalf("after %d came %d", after, e.Seq)
			}
			after, afterID = e.Seq, e.EventID
		}
	}
	wg.Wait()
}

func TestFailedUpdateLeavesNothing(t *testing.T) {
	s := open(t)
	boom := errors.New("boom")
	err := s.Update(context.Background(), func(tx *Tx) error {
		return errors.Join(tx.Save(me, message(1, "x", 0), false, 1), tx.Delete(me, 0, []int{1}, 2), boom)
	})
	if !errors.Is(err, boom) || len(events(t, s, me)) != 0 {
		t.Fatal(err)
	}
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, message(1, "x", 0), false, 1), tx.Delete(me, 0, []int{1}, 2))
	})
	if l := events(t, s, me); len(l) != 1 || l[0].Seq != 1 {
		t.Fatal(summary(l))
	}
}

func TestHugeEventIsCut(t *testing.T) {
	s := open(t)
	m := message(1, strings.Repeat("\x01🙂", 200_000), 0)
	m.Rich, m.Entities = true, []wire.Entity{{Type: "bold", Offset: 0, Length: 5}}
	update(t, s, func(tx *Tx) error {
		return errors.Join(tx.Save(me, m, false, 1), tx.Delete(me, 0, []int{1}, 2))
	})
	l := events(t, s, me)
	b, _ := json.Marshal(l[0])
	if len(b) > maxEvent || len(l[0].Message.Text) == 0 {
		t.Fatal(len(b))
	}
}

func TestReopenAndSameFileTwice(t *testing.T) {
	dir := t.TempDir()
	for range 2 {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		sha := addFile(t, s, "same")
		if left, _ := os.ReadDir(s.TempDir()); len(left) != 0 || sha == "" {
			t.Error("temporary file left")
		}
		s.Close()
	}
}
