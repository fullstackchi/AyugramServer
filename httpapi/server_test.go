package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ayugram-server/store"
	"ayugram-server/wire"
)

const (
	me         = 1000
	secretText = "private-message-text"
)

var logs lockedBuffer

type lockedBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

var (
	secretsMu sync.Mutex
	secrets   = []string{secretText, "ayusrv1://", "Bearer"}
)

// Case 32: after all tests, no secret may be in the log.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	code := m.Run()
	for _, s := range secrets {
		if strings.Contains(logs.String(), s) {
			fmt.Println("FAIL: a secret is in the log")
			code = 1
		}
	}
	os.Exit(code)
}

type env struct {
	t     *testing.T
	store *store.Store
	addr  string
	pin   [32]byte
	stop  func()
}

func start(t *testing.T, dir string) *env {
	t.Helper()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, pin, err := Certificate(dir)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(s, cert, "test").Serve(ctx, l) }()
	e := &env{t: t, store: s, addr: l.Addr().String(), pin: pin}
	e.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error("serve:", err)
		}
		s.Close()
	})
	t.Cleanup(e.stop)
	return e
}

func (e *env) update(fn func(*store.Tx) error) {
	e.t.Helper()
	if err := e.store.Update(context.Background(), fn); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) account() store.Account {
	e.update(func(tx *store.Tx) error { return tx.PutAccount(me, "Me", store.StateOK) })
	list, err := e.store.Accounts(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return list[0]
}

// publish makes one real event.
func (e *env) publish(id int, text string) {
	e.t.Helper()
	peer := wire.Peer{Type: wire.User, ID: 5}
	e.update(func(tx *store.Tx) error {
		return errors.Join(
			tx.Save(me, wire.Message{Chat: peer, From: peer, ID: id, Text: text}, false, 1),
			tx.Delete(me, 0, []int{id}, 2))
	})
}

type client struct {
	*env
	http  *http.Client
	token string
}

func (e *env) device(name string) *client {
	e.t.Helper()
	var token [32]byte
	e.update(func(tx *store.Tx) (err error) {
		token, err = tx.AddDevice(name)
		return err
	})
	secretsMu.Lock()
	secrets = append(secrets, wire.EncodeKey(token))
	secretsMu.Unlock()
	return e.client(wire.EncodeKey(token))
}

func (e *env) client(token string) *client {
	tr := &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 64, TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, // the pin replaces the usual check
		ClientSessionCache: tls.NewLRUClientSessionCache(8),
		VerifyConnection: func(s tls.ConnectionState) error {
			if s.DidResume || sha256.Sum256(s.PeerCertificates[0].Raw) != e.pin {
				return errors.New("wrong pin or resumed session")
			}
			return nil
		},
	}}
	e.t.Cleanup(tr.CloseIdleConnections)
	return &client{e, &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, token}
}

type result struct {
	status int
	header http.Header
	body   []byte
	err    error
}

func (r result) code() string {
	var v struct{ Error struct{ Code string } }
	json.Unmarshal(r.body, &v)
	return v.Error.Code
}

type page struct {
	LogID   string `json:"log_id"`
	LastSeq int64  `json:"last_seq"`
	Events  []wire.Event
}

func (r result) page(t *testing.T) (p page) {
	t.Helper()
	if err := json.Unmarshal(r.body, &p); err != nil || r.status != 200 {
		t.Fatalf("%d %s %v", r.status, r.body, err)
	}
	return p
}

// get also checks case 5 for every answer of every test.
func (c *client) get(path string, header ...string) (r result) {
	req, err := http.NewRequest("GET", "https://"+c.addr+path, nil)
	if err != nil {
		return result{err: err}
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	if resp.ContentLength < 0 || resp.TransferEncoding != nil || resp.ProtoMajor != 1 || resp.StatusCode/100 == 3 {
		c.t.Errorf("%s: length %d, encoding %v, %s, %d", path, resp.ContentLength, resp.TransferEncoding, resp.Proto, resp.StatusCode)
	}
	r = result{status: resp.StatusCode, header: resp.Header}
	r.body, r.err = io.ReadAll(resp.Body)
	return r
}

func (c *client) events(a store.Account, query string) result {
	return c.get(fmt.Sprintf("/v1/accounts/%d/events?log_id=%s%s", a.UserID, a.LogID, query))
}

// Case 3, and what a request without a token may learn.
func TestToken(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	good := e.device("one")
	var info struct{ Device struct{ Name string } }
	if r := good.get("/v1/server"); r.status != 200 || json.Unmarshal(r.body, &info) != nil || info.Device.Name != "one" {
		t.Errorf("%+v", r)
	}
	for _, token := range []string{"", "x", good.token[:42], good.token + "A", strings.Repeat("A", 43)} {
		for _, path := range []string{"/v1/server", "/nothing"} {
			if r := e.client(token).get(path); r.status != 401 || r.code() != "unauthorized" {
				t.Errorf("token %d characters: %d", len(token), r.status)
			}
		}
	}
	if r := e.client("").get("/v1/server", "Authorization", "Basic "+good.token); r.status != 401 {
		t.Error("other scheme:", r.status)
	}
}

// Case 4.
func TestRevoke(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	a := e.account()
	one, two := e.device("one"), e.device("two")
	type answer struct {
		result
		after time.Duration
	}
	poll := func(c *client) chan answer {
		ch, begin := make(chan answer, 1), time.Now()
		go func() { r := c.events(a, "&after=0&wait=6"); ch <- answer{r, time.Since(begin)} }()
		return ch
	}
	first, second := poll(one), poll(two)
	time.Sleep(1500 * time.Millisecond) // both must have arrived, also on a busy computer
	devices, _ := e.store.Devices(context.Background())
	e.update(func(tx *store.Tx) error { _, err := tx.RemoveDevice(devices[0].ID); return err })
	if r := <-first; r.err == nil || r.after > 5*time.Second {
		t.Errorf("revoked device: %d after %v", r.status, r.after)
	}
	if r := one.get("/v1/server"); r.status != 401 {
		t.Error("revoked token:", r.status)
	}
	if r := <-second; r.status != 200 || r.after < 6*time.Second {
		t.Errorf("other device: %d %v after %v", r.status, r.err, r.after)
	}
}

// Case 6.
func TestLongPoll(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	a, c := e.account(), e.device("one")
	begin := time.Now()
	if p := c.events(a, "&after=0&wait=1").page(t); len(p.Events) != 0 || p.Events == nil || time.Since(begin) < time.Second {
		t.Errorf("%+v after %v", p, time.Since(begin))
	}
	go func() {
		time.Sleep(time.Second)
		e.publish(1, "x")
	}()
	begin = time.Now()
	p := c.events(a, "&after=0&wait=30").page(t)
	if d := time.Since(begin); len(p.Events) != 1 || d < time.Second || d > 3*time.Second {
		t.Errorf("%d events after %v", len(p.Events), d)
	}
	// Stopping ends a waiting request at once.
	ch := make(chan result, 1)
	go func() { ch <- c.events(a, "&after=1&after_id="+p.Events[0].EventID+"&wait=30") }()
	time.Sleep(300 * time.Millisecond)
	begin = time.Now()
	e.stop()
	if r := <-ch; r.status != 503 || r.header.Get("Retry-After") == "" || time.Since(begin) > 3*time.Second {
		t.Errorf("%+v", r)
	}
}

// Case 7.
func TestPagesAndParameters(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	a, c := e.account(), e.device("one")
	const count = 14
	for i := range count {
		e.publish(i+1, strings.Repeat("x", 300_000))
	}
	for _, limit := range []string{"", "&limit=3", "&limit=200"} {
		after, afterID, pages := int64(0), "", 0
		for after < count {
			r := c.events(a, fmt.Sprintf("&after=%d&after_id=%s%s", after, afterID, limit))
			p := r.page(t)
			if len(r.body) > 8<<20 || len(p.Events) == 0 || p.LastSeq != count {
				t.Fatalf("%d bytes, %d events", len(r.body), len(p.Events))
			}
			for _, ev := range p.Events {
				if ev.Seq != after+1 {
					t.Fatalf("after %d came %d", after, ev.Seq)
				}
				after, afterID = ev.Seq, ev.EventID
			}
			pages++
		}
		if pages < 3 {
			t.Error("a page was too large")
		}
	}
	id := strings.Repeat("a", 32)
	for _, q := range []string{
		"", "after=0", "log_id=" + a.LogID, "log_id=x&after=0", "log_id=" + a.LogID + "&after=-1", "log_id=" + a.LogID + "&after=x",
		"log_id=" + a.LogID + "&after=1", "log_id=" + a.LogID + "&after=1&after_id=zz",
		"log_id=" + a.LogID + "&after=0&limit=0", "log_id=" + a.LogID + "&after=0&limit=201", "log_id=" + a.LogID + "&after=0&wait=61",
		"log_id=" + a.LogID + "&after=0&wait=", "log_id=" + a.LogID + "&after=99999999999999999999&after_id=" + id,
	} {
		if r := c.get("/v1/accounts/1000/events?" + q); r.status != 400 || r.code() != "bad_request" {
			t.Errorf("%q: %d %s", q, r.status, r.code())
		}
	}
	for path, code := range map[string]string{
		"/": "not_found", "/v1": "not_found", "/v1/server/": "not_found", "//v1/server": "not_found", "/v1/x/../server": "not_found",
		"/v1/accounts/7/events?after=0&log_id=" + id: "unknown_account", "/v1/accounts/x/events": "unknown_account",
		"/v1/files/" + strings.Repeat("a", 64): "unknown_file", "/v1/files/..%2f..%2fayugram.db": "unknown_file",
	} {
		if r := c.get(path); r.status != 404 || r.code() != code {
			t.Errorf("%s: %d %s", path, r.status, r.code())
		}
	}
	req, _ := http.NewRequest("POST", "https://"+e.addr+"/v1/server", strings.NewReader("x"))
	req.Header.Set("Authorization", "Bearer "+c.token)
	if resp, err := c.http.Do(req); err != nil || resp.StatusCode != 400 {
		t.Error(resp, err)
	}
}

// Case 9.
func TestPosition(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	a, c := e.account(), e.device("one")
	e.publish(1, "x")
	e.publish(2, "y")
	ev := c.events(a, "&after=0").page(t).Events
	if p := c.events(a, "&after=1&after_id="+ev[0].EventID).page(t); len(p.Events) != 1 {
		t.Error("good position refused")
	}
	other := a
	other.LogID = strings.Repeat("0", 32)
	for name, r := range map[string]result{
		"other log":   c.events(other, "&after=0"),
		"too large":   c.events(a, "&after=3&after_id="+ev[1].EventID),
		"wrong event": c.events(a, "&after=2&after_id="+ev[0].EventID),
	} {
		var body struct {
			LogID string `json:"log_id"`
		}
		json.Unmarshal(r.body, &body)
		if r.status != 409 || r.code() != "position_invalid" || body.LogID != a.LogID {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// A waiting client learns of a new log.
	ch := make(chan result, 1)
	go func() { ch <- c.events(a, "&after=2&after_id="+ev[1].EventID+"&wait=30") }()
	time.Sleep(300 * time.Millisecond)
	e.update(func(tx *store.Tx) error {
		return errors.Join(tx.RemoveAccount(me), tx.PutAccount(me, "Me", store.StateOK))
	})
	if r := <-ch; r.status != 409 {
		t.Error("new log during a long poll:", r.status)
	}
}

// Case 10.
func TestRestoredBackup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := start(t, dir)
	a, token := e.account(), e.device("one").token
	e.publish(1, "one")
	e.stop()
	db := filepath.Join(dir, "ayugram.db")
	backup, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}

	e = start(t, dir)
	e.publish(2, "lost two")
	e.publish(3, "lost three")
	seen := e.client(token).events(a, "&after=0").page(t).Events
	e.stop()
	for _, name := range []string{db, db + "-wal", db + "-shm"} {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(db, backup, 0o600); err != nil {
		t.Fatal(err)
	}

	e = start(t, dir)
	for id := 11; id < 15; id++ {
		e.publish(id, "new")
	}
	c := e.client(token)
	if r := c.events(a, "&after=3&after_id="+seen[2].EventID); r.status != 409 {
		t.Error("the client would miss events:", r.status)
	}
	if p := c.events(a, "&after=0").page(t); len(p.Events) != 5 || p.LogID != a.LogID {
		t.Errorf("%d events", len(p.Events))
	}
}

// Case 25, server side.
func TestFiles(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	e.account()
	c := e.device("one")
	content := bytes.Repeat([]byte("0123456789abcdef"), 20_000)
	path := filepath.Join(e.store.TempDir(), "x")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, err := e.store.AddFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if r := c.get("/v1/files/" + sha); r.status != 404 {
		t.Error("unpublished file:", r.status)
	}
	size := int64(len(content))
	peer := wire.Peer{Type: wire.User, ID: 5}
	e.update(func(tx *store.Tx) error {
		return errors.Join(
			tx.Save(me, wire.Message{Chat: peer, From: peer, ID: 1, Text: secretText, Media: &wire.Media{Type: "document", ID: 9, File: &wire.File{MimeType: "a/b", Size: &size}}}, false, 1),
			tx.MediaStored("d9", sha), tx.Delete(me, 0, []int{1}, 2))
	})
	for _, h := range []struct {
		rang   string
		status int
		from   int
	}{{"", 200, 0}, {"bytes=0-", 206, 0}, {"bytes=100001-", 206, 100001}, {"bytes=319999-", 206, 319999}, {"bytes=5-9", 200, 0}, {"bytes=-5", 200, 0}, {"bytes=1-,3-", 200, 0}} {
		r := c.get("/v1/files/"+sha, "Range", h.rang)
		if r.status != h.status || !bytes.Equal(r.body, content[h.from:]) || r.header.Get("Accept-Ranges") != "bytes" {
			t.Errorf("%q: %d, %d bytes", h.rang, r.status, len(r.body))
		}
		if want := fmt.Sprintf("bytes %d-%d/%d", h.from, size-1, size); h.status == 206 && r.header.Get("Content-Range") != want {
			t.Error(r.header.Get("Content-Range"))
		}
	}
	for _, rang := range []string{"bytes=320000-", "bytes=999999999999-"} {
		if r := c.get("/v1/files/"+sha, "Range", rang); r.status != 416 || r.code() != "bad_range" {
			t.Errorf("%q: %d", rang, r.status)
		}
	}
	// A damaged file is reported as missing, never served.
	stored := filepath.Join(filepath.Dir(e.store.TempDir()), "files", sha[:2], sha[2:])
	if err := os.Truncate(stored, 10); err != nil {
		t.Fatal(err)
	}
	if r := c.get("/v1/files/" + sha); r.status != 404 || r.code() != "unknown_file" {
		t.Error("damaged file:", r.status)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	a, c, other := e.account(), e.device("one"), e.device("two")
	if r := c.get("/v1/server"); r.status != 200 { // from now on, this address is known
		t.Fatal(r.status, r.err)
	}
	results := make(chan result, 40)
	for range 40 {
		go func() { results <- c.events(a, "&after=0&wait=6") }()
	}
	time.Sleep(2 * time.Second)
	if r := other.get("/v1/server"); r.status != 200 {
		t.Error("another device is blocked:", r.status)
	}
	count := map[int]int{}
	for range 40 {
		count[(<-results).status]++
	}
	if count[200] != 32 || count[429] != 8 {
		t.Error(count)
	}
	if r := c.get("/v1/server"); r.status != 200 {
		t.Error("the limit did not recover:", r.status)
	}

	// Silent connections: the ones above the limit are closed at once, the
	// others after the header timeout.
	// The address is known because of its valid token, so it may use them all.
	c.http.CloseIdleConnections()
	other.http.CloseIdleConnections()
	time.Sleep(200 * time.Millisecond)
	var conns []net.Conn
	for range maxConnsPerIP + 20 {
		conn, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conns = append(conns, conn)
	}
	closed := func(wait time.Duration) int {
		var n atomic.Int32
		var wg sync.WaitGroup
		for _, conn := range conns {
			conn.SetReadDeadline(time.Now().Add(wait))
			wg.Go(func() {
				if _, err := conn.Read(make([]byte, 1)); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
					n.Add(1)
				}
			})
		}
		wg.Wait()
		return int(n.Load())
	}
	if n := closed(5 * time.Second); n != 20 {
		t.Errorf("%d connections closed at once, want 20", n)
	}
	if n := closed(12 * time.Second); n != len(conns) {
		t.Errorf("%d of %d closed after the timeout", n, len(conns))
	}
	if r := c.get("/v1/server"); r.status != 200 {
		t.Error("no recovery:", r.status, r.err)
	}
}

func TestCertificateStays(t *testing.T) {
	dir := t.TempDir()
	_, one, err1 := Certificate(dir)
	cert, two, err2 := Certificate(dir)
	if err1 != nil || err2 != nil || one != two || one != sha256.Sum256(cert.Certificate[0]) {
		t.Fatal(err1, err2)
	}
}

// Strangers without a token keep opening connections. The owner must get
// through, from an address where nobody has used a token yet too.
func TestStrangers(t *testing.T) {
	t.Parallel()
	e := start(t, t.TempDir())
	c := e.device("Laptop")
	from := func(ip ...byte) net.Dialer {
		return net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IP(ip)}, Timeout: 5 * time.Second}
	}
	get := func(d net.Dialer) error {
		h := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true, DialContext: d.DialContext, TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}}
		r, _ := http.NewRequest("GET", "https://"+e.addr+"/v1/server", nil)
		r.Header.Set("Authorization", "Bearer "+c.token)
		a, err := h.Do(r)
		if err != nil {
			return err
		}
		a.Body.Close()
		if a.StatusCode != 200 {
			return errors.New(a.Status)
		}
		return nil
	}
	owner := from(127, 0, 0, 1)
	if err := get(owner); err != nil {
		t.Fatal(err)
	}
	var open atomic.Int32
	var wg sync.WaitGroup
	attack := func(connections int, ip ...byte) {
		for range connections {
			d := from(ip...)
			conn, err := d.Dial("tcp", e.addr)
			if err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				defer conn.Close()
				conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
					open.Add(1) // the server has not closed it
					conn.SetReadDeadline(time.Now().Add(strangerTime))
					if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
						t.Error("a silent connection stays open")
					}
				}
			})
		}
	}
	for ip := range 4 {
		attack(130, 127, 0, 1, byte(1+ip))
	}
	time.Sleep(time.Second)
	for range 10 {
		if err := get(owner); err != nil {
			t.Error("the owner is locked out:", err)
		}
	}
	if err := get(from(127, 0, 2, 1)); err != nil {
		t.Error("a new address of the owner is locked out:", err)
	}
	wg.Wait()
	if n := open.Load(); n != 4*maxStrangersPerIP {
		t.Errorf("four strangers had %d connections", n)
	}

	// Very many addresses take all places of strangers, but not of the owner.
	for ip := range 40 {
		attack(maxStrangersPerIP, 127, 0, 3, byte(1+ip))
	}
	time.Sleep(time.Second)
	if err := get(owner); err != nil {
		t.Error("the owner is locked out by many addresses:", err)
	}
	open.Store(0)
	wg.Wait()
	if n := open.Load(); n != maxStrangers {
		t.Errorf("%d strangers were served at the same time", n)
	}
}

// A restarted server still knows the addresses of the owner.
func TestKnownAfterRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := start(t, dir)
	c := e.device("Laptop")
	if a := c.get("/v1/server"); a.status != 200 {
		t.Fatal(a.status)
	}
	e.stop()
	e = start(t, dir)
	for range maxStrangersPerIP + 5 {
		conn, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("a known address is treated like a stranger:", err)
		}
	}
	// Old ones are not read.
	list, err := e.store.Networks(context.Background(), time.Now().Add(time.Minute))
	if err != nil || len(list) != 0 {
		t.Error(list, err)
	}
}

type slowWriter struct {
	http.ResponseWriter
	deadlines []time.Time
	blocks    int
}

func (w *slowWriter) SetWriteDeadline(at time.Time) error {
	w.deadlines = append(w.deadlines, at)
	return nil
}

func (w *slowWriter) Write(b []byte) (int, error) {
	w.blocks++
	if limit := time.Until(w.deadlines[len(w.deadlines)-1]); len(w.deadlines) <= w.blocks || limit > writeTimeout || limit < writeTimeout/2 {
		return 0, fmt.Errorf("block %d: %v left", w.blocks, limit)
	}
	return len(b), nil
}

// A client that stops reading must not hold a connection for ever, and a slow
// one gets new time for every block.
func TestWriteDeadlines(t *testing.T) {
	w := &slowWriter{ResponseWriter: httptest.NewRecorder()}
	send(w, 200, strings.NewReader(strings.Repeat("x", 5*blockSize)), 5*blockSize)
	if w.blocks != 5 || len(w.deadlines) != 6 {
		t.Errorf("%d blocks and %d time limits", w.blocks, len(w.deadlines))
	}
}

func TestKeyIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such permissions")
	}
	dir := t.TempDir()
	if _, _, err := Certificate(dir); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		if i, err := f.Info(); err != nil || i.Mode().Perm() != 0o600 {
			t.Error(f.Name(), i.Mode(), err)
		}
	}
}
