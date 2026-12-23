package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ayugram-server/wire"
)

func TestMain(m *testing.M) {
	beTheProgram() // the stand starts this file again
	os.Exit(m.Run())
}

const testUser = 1000000042

// call makes one call and returns the answer.
func (s *session) call(path string) (out sent) {
	s.t.Helper()
	resp, err := http.Post(s.commands+path, "", nil)
	if err != nil {
		s.t.Fatal(path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		s.t.Fatalf("%s: %d %s", path, resp.StatusCode, b)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		s.t.Fatal(path, err)
	}
	return out
}

// news returns all events of the account.
func (s *session) news() (list []wire.Event) {
	s.t.Helper()
	var info struct {
		Accounts []struct {
			UserID string `json:"user_id"`
			State  string
			LogID  string `json:"log_id"`
		}
	}
	_, b, err := s.get("/v1/server", "")
	if err != nil || json.Unmarshal(b, &info) != nil || len(info.Accounts) != 1 || info.Accounts[0].UserID != fmt.Sprint(testUser) {
		s.t.Fatalf("%s %v", b, err)
	}
	for after := (wire.Event{}); ; after = list[len(list)-1] {
		var page events
		status, b, err := s.get(fmt.Sprintf("/v1/accounts/%d/events?limit=200&after=%d&after_id=%s&log_id=%s", testUser, after.Seq, after.EventID, info.Accounts[0].LogID), "")
		if err != nil || status != 200 || json.Unmarshal(b, &page) != nil {
			s.t.Fatalf("%d %s %v", status, b, err)
		}
		if len(page.Events) == 0 {
			return list
		}
		list = append(list, page.Events...)
	}
}

// find waits for the events of one message. Files take long on a busy small
// server.
func (s *session) find(m sent, count int) []wire.Event {
	s.t.Helper()
	var found []wire.Event
	for end := time.Now().Add(100 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		found = nil
		for _, e := range s.news() {
			if e.Message != nil && e.Message.ID == m.ID && e.Message.Chat.ID == chatIDs[m.Chat] {
				found = append(found, e)
			}
		}
		if len(found) == count {
			return found
		}
	}
	for _, e := range found {
		s.t.Logf("%s %q, edited at %d", e.Type, e.Message.Text, e.Message.EditDate)
	}
	s.t.Fatalf("%s %d has %d events, not %d", m.Chat, m.ID, len(found), count)
	return nil
}

var chatIDs = map[string]int64{"private": 1000000001, "group": 3000000001, "supergroup": 2000000001, "channel": 2000000002}

// hasFile downloads the file of an event and compares it with what was sent.
func (s *session) hasFile(e wire.Event, m sent) {
	s.t.Helper()
	if e.Message.Media == nil || e.Message.Media.File == nil {
		s.t.Fatalf("%s %d has no file", m.Chat, m.ID)
	}
	f := e.Message.Media.File
	if f.Status != wire.Available || f.SHA256 != m.SHA256 {
		s.t.Fatalf("%s %d: %+v", m.Chat, m.ID, f)
	}
	status, b, err := s.get("/v1/files/"+f.SHA256, "")
	if sum := sha256.Sum256(b); err != nil || status != 200 || len(b) != m.Size || hex.EncodeToString(sum[:]) != m.SHA256 {
		s.t.Errorf("%s %d: %d, %d bytes, %v", m.Chat, m.ID, status, len(b), err)
	}
}

// TestStand uses every call of docs/devserver.md.
// waitWhile makes a call while a client waits for news, and returns the answer
// to that client.
func (s *session) waitWhile(call string) string {
	s.t.Helper()
	list := s.news()
	last := list[len(list)-1]
	_, b, _ := s.get("/v1/server", "")
	var info struct {
		Accounts []struct {
			LogID string `json:"log_id"`
		}
	}
	if err := json.Unmarshal(b, &info); err != nil {
		s.t.Fatal(err)
	}
	address := fmt.Sprintf("https://%s:%d/v1/accounts/%d/events?wait=50&after=%d&after_id=%s&log_id=%s",
		s.link.Host, s.link.Port, testUser, last.Seq, last.EventID, info.Accounts[0].LogID)
	called := make(chan time.Time, 1)
	time.AfterFunc(time.Second, func() {
		called <- time.Now()
		if resp, err := http.Post(s.commands+call, "", nil); err != nil || resp.StatusCode != 200 {
			s.t.Error(call, resp, err)
		}
	})
	for range 10 {
		req, _ := http.NewRequest("GET", address, nil)
		req.Header.Set("Authorization", "Bearer "+wire.EncodeKey(s.link.Token))
		resp, err := s.http.Do(req)
		if err != nil { // the call has ended the connection
			time.Sleep(200 * time.Millisecond)
			continue
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if d := time.Since(<-called); err != nil || d > 20*time.Second {
			s.t.Error("the client waited", d, err)
		}
		return string(b)
	}
	s.t.Fatal("no answer")
	return ""
}

func TestStand(t *testing.T) {
	s, stop := connect(t, func(ctx context.Context, w io.Writer) error {
		return runStand(ctx, testUser, "127.0.0.1:0", "127.0.0.1:0", t.TempDir(), w)
	})
	t.Cleanup(stop)

	// Every kind of message in every chat, edited and deleted.
	kinds := []string{"text=hello", "media=photo&text=look", "media=voice&size=20000", "media=document&size=700000", "media=once", "text=soon+gone&timer=86400"}
	var all []sent
	for chat := range chatIDs {
		for _, kind := range kinds {
			if kind == "media=once" && chat != "private" {
				continue // Telegram has them only in private chats
			}
			all = append(all, s.call("/send?chat="+chat+"&"+kind))
		}
	}
	// The files of the private chat are deleted without an edit, so right away.
	for _, m := range all {
		if m.Chat == "private" && m.SHA256 != "" {
			continue
		}
		s.call(fmt.Sprintf("/edit?chat=%s&id=%d&text=changed", m.Chat, m.ID))
	}
	for _, m := range all {
		s.call(fmt.Sprintf("/delete?chat=%s&id=%d", m.Chat, m.ID))
	}
	for _, m := range all {
		edited := !(m.Chat == "private" && m.SHA256 != "")
		want := 1
		if edited {
			want = 2
		}
		list := s.find(m, want)
		last := list[len(list)-1]
		if last.Type != "deleted" || edited && (list[0].Type != "edited" || last.Message.Text != "changed") {
			t.Errorf("%s %d: %+v", m.Chat, m.ID, list)
		}
		if d := time.Now().Unix() - last.Message.Date; d < 0 || d > 600 {
			t.Errorf("%s %d is %d s old", m.Chat, m.ID, d)
		}
		if m.SHA256 != "" {
			s.hasFile(last, m)
		}
	}

	// A view-once photo that was opened elsewhere, but not deleted.
	once := s.call("/send?chat=private&media=once")
	s.call(fmt.Sprintf("/open?chat=private&id=%d", once.ID))
	opened := s.find(once, 1)[0]
	if opened.Message.Media.TTLSeconds == 0 {
		t.Errorf("not a view-once photo: %+v", opened.Message.Media)
	}
	s.hasFile(opened, once)

	// Viewers of a story arrive as given, and at once in a client that waits.
	given := `[{"user":{"type":"user","id":"1000000001"},"date":1790010060,"reaction":{"type":"emoji","emoji":"❤"}},{"future":1}]`
	if raw := s.waitWhile("/viewers?story=7&viewers=" + url.QueryEscape(given)); !strings.Contains(raw, `"story_id":7`) ||
		!strings.Contains(raw, `"type":"story_viewers"`) || !strings.Contains(raw, `"viewers":`+given) {
		t.Errorf("viewers: %s", raw)
	}

	// Nothing arrives while the connection is broken, and everything after it.
	s.call("/break")
	away := s.call("/send?chat=group&text=while+away")
	s.call(fmt.Sprintf("/edit?chat=group&id=%d&text=changed+while+away", away.ID))
	time.Sleep(time.Second)
	for _, e := range s.news() {
		if e.Message != nil && e.Message.ID == away.ID {
			t.Error("the connection was not broken")
		}
	}
	s.call("/restore")
	kept := s.call("/send?chat=supergroup&media=photo")
	s.call(fmt.Sprintf("/delete?chat=supergroup&id=%d", kept.ID))
	s.hasFile(s.find(kept, 1)[0], kept)

	// The program is killed and has the same data afterwards.
	before := len(s.news())
	large := s.call("/send?chat=private&media=document&size=30000000")
	s.call("/restart")
	s.call(fmt.Sprintf("/delete?chat=private&id=%d", large.ID))
	s.hasFile(s.find(large, 1)[0], large)
	if n := len(s.news()); n != before+1 {
		t.Errorf("%d events before the restart, %d after it", before, n)
	}

	// The connection of the client breaks in the middle of a file.
	s.call("/cut?bytes=2000000")
	_, part, err := s.get("/v1/files/"+large.SHA256, "")
	if err == nil || len(part) < 1<<20 || len(part) > 2000000 {
		t.Errorf("not cut: %d bytes, %v", len(part), err)
	}
	status, rest, err := s.get("/v1/files/"+large.SHA256, fmt.Sprintf("bytes=%d-", len(part)))
	if sum := sha256.Sum256(append(part, rest...)); err != nil || status != 206 || hex.EncodeToString(sum[:]) != large.SHA256 {
		t.Error("the rest is wrong:", status, err)
	}

	// 5,000 deletions at once.
	before = len(s.news())
	many := s.call("/send?chat=supergroup&text=one+of+many&count=5000")
	s.call(fmt.Sprintf("/delete?chat=supergroup&id=%d&count=5000", many.ID))
	n := 0
	for end := time.Now().Add(60 * time.Second); n != 5000 && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		n = len(s.news()) - before
	}
	if n != 5000 {
		t.Errorf("%d of 5,000 deletions", n)
	}

	for _, wrong := range []string{"/send?chat=nobody", "/send?chat=private&media=film", "/send?chat=private&txt=typo", "/edit?chat=private&id=1&text=a", "/delete?chat=private", "/send?chat=private&media=photo&size=5"} {
		if resp, err := http.PostForm(s.commands+wrong, url.Values{}); err != nil || resp.StatusCode != 400 {
			t.Error(wrong, resp, err)
		} else {
			resp.Body.Close()
		}
	}
}

func TestControlOnlyLocal(t *testing.T) {
	if l, err := localListener("0.0.0.0:0"); err == nil {
		l.Close()
		t.Error("commands from the network")
	}
}
