package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"ayugram-server/wire"
)

type session struct {
	t        *testing.T
	link     wire.Link
	raw      string
	commands string
	http     *http.Client
}

func launch(t *testing.T, data string) (*session, func()) {
	t.Helper()
	return connect(t, func(ctx context.Context, w io.Writer) error {
		return run(ctx, "../../docs/protocol-fixtures", "127.0.0.1:0", "127.0.0.1:0", data, w)
	})
}

// connect starts one of the two modes and reads what it prints.
func connect(t *testing.T, start func(context.Context, io.Writer) error) (*session, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := start(ctx, w)
		w.CloseWithError(errors.Join(errors.New("stopped"), err))
		done <- err
	}()
	lines := bufio.NewScanner(r)
	s := &session{t: t}
	if lines.Scan() {
		s.raw = lines.Text()
	}
	if lines.Scan() {
		s.commands = strings.TrimPrefix(lines.Text(), "commands: ")
	}
	var err error
	if s.link, err = wire.ParseLink(s.raw); err != nil {
		t.Fatal(err, lines.Err())
	}
	s.http = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(c tls.ConnectionState) error {
		if sha256.Sum256(c.PeerCertificates[0].Raw) != s.link.Pin {
			return errors.New("wrong pin")
		}
		return nil
	}}}}
	stop := func() {
		s.http.CloseIdleConnections()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	return s, sync.OnceFunc(stop)
}

func (s *session) get(path, rang string) (int, []byte, error) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("https://%s:%d%s", s.link.Host, s.link.Port, path), nil)
	req.Header.Set("Authorization", "Bearer "+wire.EncodeKey(s.link.Token))
	if rang != "" {
		req.Header.Set("Range", rang)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func (s *session) command(path string) {
	resp, err := http.Post(s.commands+path, "", nil)
	if err != nil || resp.StatusCode != 200 {
		s.t.Fatal(path, resp, err)
	}
	resp.Body.Close()
}

type events struct {
	LogID  string `json:"log_id"`
	Events []wire.Event
}

func (s *session) all() (e events) {
	var info struct {
		Accounts []struct {
			UserID string `json:"user_id"`
			State  string
			LogID  string `json:"log_id"`
		}
	}
	_, b, _ := s.get("/v1/server", "")
	if err := json.Unmarshal(b, &info); err != nil || len(info.Accounts) != 2 || info.Accounts[0].State != "login_required" {
		s.t.Fatalf("%s %v", b, err)
	}
	a := info.Accounts[1]
	status, b, _ := s.get("/v1/accounts/"+a.UserID+"/events?after=0&log_id="+a.LogID, "")
	if err := json.Unmarshal(b, &e); err != nil || status != 200 {
		s.t.Fatal(status, err)
	}
	return e
}

func TestDevServer(t *testing.T) {
	data := t.TempDir()
	s, stop := launch(t, data)
	t.Cleanup(func() { stop() })
	first := s.all()
	if len(first.Events) != 19 || first.Events[16].Type != "future_event" {
		t.Fatal(len(first.Events))
	}
	files := 0
	for _, e := range first.Events {
		if e.Message == nil {
			continue
		}
		for _, m := range e.Message.Files() {
			if m.File.Status != wire.Available {
				continue
			}
			files++
			status, b, err := s.get("/v1/files/"+m.File.SHA256, "")
			if sum := sha256.Sum256(b); err != nil || status != 200 || hex.EncodeToString(sum[:]) != m.File.SHA256 {
				t.Errorf("file of event %d: %d %v", e.Seq, status, err)
			}
		}
	}
	if files < 8 {
		t.Error("only", files, "files")
	}

	// Case 25: a cut transfer continues with Range.
	sha := first.Events[1].Message.Media.File.SHA256
	s.command("/cut?files=1")
	_, half, err := s.get("/v1/files/"+sha, "")
	if err == nil || len(half) == 0 {
		t.Fatalf("not cut: %d bytes, %v", len(half), err)
	}
	status, rest, err := s.get("/v1/files/"+sha, fmt.Sprintf("bytes=%d-", len(half)))
	if sum := sha256.Sum256(append(half, rest...)); err != nil || status != 206 || hex.EncodeToString(sum[:]) != sha {
		t.Error("continued file is wrong:", status, err)
	}

	s.command("/publish")
	if e := s.all(); len(e.Events) != 20 || e.LogID != first.LogID {
		t.Error("publish:", len(e.Events))
	}
	link := s.raw
	stop()

	s, stop = launch(t, data)
	if s.link.Token != mustParse(t, link).Token || s.link.Pin != mustParse(t, link).Pin {
		t.Error("the link changed")
	}
	if e := s.all(); len(e.Events) != 20 || e.LogID != first.LogID {
		t.Error("after a restart:", len(e.Events))
	}
	s.command("/new-log")
	if e := s.all(); len(e.Events) != 19 || e.LogID == first.LogID {
		t.Error("new log:", len(e.Events))
	}
}

func mustParse(t *testing.T, s string) wire.Link {
	l, err := wire.ParseLink(s)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
