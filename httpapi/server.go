// Package httpapi serves the store as described in docs/PROTOCOL.md.
package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ayugram-server/store"
	"ayugram-server/wire"
)

const (
	revokeInterval = 2 * time.Second
	writeTimeout   = 60 * time.Second // for each block
	blockSize      = 32 << 10
)

type Server struct {
	// Handler answers the requests. The development server wraps it.
	Handler http.Handler

	store   *store.Store
	cert    tls.Certificate
	version string
	devices devices
	stop    context.Context // done when long polls must end
}

func New(s *store.Store, cert tls.Certificate, version string) *Server {
	srv := &Server{store: s, cert: cert, version: version, stop: context.Background()}
	srv.devices.conns = map[net.Conn]int64{}
	srv.devices.open = map[int64]int{}
	srv.Handler = http.HandlerFunc(srv.serve)
	return srv
}

type connKey struct{}

// Serve answers requests until ctx is done.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.stop = ctx
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	h := &http.Server{
		Handler:           s.Handler,
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second, // also for the TLS handshake
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          log.New(errorLog{}, "", 0),
		TLSConfig: &tls.Config{
			Certificates:           []tls.Certificate{s.cert},
			MinVersion:             tls.VersionTLS12,
			SessionTicketsDisabled: true, // every handshake must show the certificate
		},
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c.(*tls.Conn).NetConn())
		},
		ConnState: func(c net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				s.devices.forget(c.(*tls.Conn).NetConn())
			}
		},
	}
	networks, err := s.store.Networks(ctx, time.Now().Add(-knownTime))
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return err
	}
	known := map[netip.Prefix]time.Time{}
	for text, seen := range networks {
		if p, err := netip.ParsePrefix(text); err == nil {
			known[p] = seen
		}
	}
	go s.watchRevoked(ctx)
	done := make(chan error, 1)
	go func() {
		done <- h.ServeTLS(&limitListener{Listener: l, perIP: map[netip.Prefix]count{}, known: known}, "", "")
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	// Give running answers a moment, then cut the rest.
	wait, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	if h.Shutdown(wait) != nil {
		h.Close()
	}
	return nil
}

// errorLog keeps the messages of net/http except for failed handshakes, which
// any port scanner causes.
type errorLog struct{}

func (errorLog) Write(b []byte) (int, error) {
	if !strings.Contains(string(b), "TLS handshake error") {
		slog.Error("http", "message", strings.TrimSpace(string(b)))
	}
	return len(b), nil
}

// watchRevoked closes the connections of removed devices. Another process may
// have removed them, so it asks the database.
func (s *Server) watchRevoked(ctx context.Context) {
	tick := time.NewTicker(revokeInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		list, err := s.store.Devices(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("read devices", "error", err)
			}
			continue
		}
		valid := map[int64]bool{}
		for _, d := range list {
			valid[d.ID] = true
		}
		s.devices.closeExcept(valid)
	}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	device, ok, err := s.authorize(r)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if !ok {
		w.Header().Set("Connection", "close")
		fail(w, http.StatusUnauthorized, "unauthorized", "Unknown or revoked token.")
		return
	}
	conn := r.Context().Value(connKey{}).(*limitConn)
	if conn.trust() {
		now := time.Now()
		if err := s.store.Update(r.Context(), func(t *store.Tx) error {
			return t.PutNetwork(conn.ip.String(), now, now.Add(-knownTime))
		}); err != nil && r.Context().Err() == nil {
			slog.Error("store a known address", "error", err)
		}
	}
	if r.Method != http.MethodGet || r.ContentLength != 0 {
		w.Header().Set("Connection", "close") // do not read the body
		fail(w, http.StatusBadRequest, "bad_request", "Only GET without a body is supported.")
		return
	}
	if !s.devices.begin(conn, device.ID) {
		w.Header().Set("Retry-After", "5")
		fail(w, http.StatusTooManyRequests, "too_many_requests", "Too many open requests.")
		return
	}
	defer s.devices.end(device.ID)

	path := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	switch {
	case len(path) == 2 && path[0] == "v1" && path[1] == "server":
		s.info(w, r, device)
	case len(path) == 4 && path[0] == "v1" && path[1] == "accounts" && path[3] == "events":
		s.events(w, r, path[2])
	case len(path) == 3 && path[0] == "v1" && path[1] == "files":
		s.file(w, r, path[2])
	default:
		fail(w, http.StatusNotFound, "not_found", "Unknown path.")
	}
}

func (s *Server) authorize(r *http.Request) (store.Device, bool, error) {
	h, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return store.Device{}, false, nil
	}
	token, ok := wire.DecodeKey(h)
	if !ok {
		return store.Device{}, false, nil
	}
	return s.store.FindDevice(r.Context(), token)
}

func (s *Server) info(w http.ResponseWriter, r *http.Request, d store.Device) {
	accounts, err := s.store.Accounts(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	answer(w, http.StatusOK, map[string]any{
		"protocol":       1,
		"server_version": s.version,
		"server_time":    time.Now().Unix(),
		"device":         map[string]string{"name": d.Name},
		"accounts":       accounts,
	})
}

var hexID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (s *Server) events(w http.ResponseWriter, r *http.Request, user string) {
	account, err := strconv.ParseInt(user, 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "unknown_account", "No such account.")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	after, ok1 := number(q, "after", -1, 0, 1<<62)
	limit, ok2 := number(q, "limit", 100, 1, 200)
	wait, ok3 := number(q, "wait", 0, 0, 60)
	logID, afterID := q.Get("log_id"), q.Get("after_id")
	if err != nil || !ok1 || !ok2 || !ok3 || !hexID.MatchString(logID) || after > 0 && !hexID.MatchString(afterID) {
		fail(w, http.StatusBadRequest, "bad_request", "Wrong or missing parameter.")
		return
	}
	timeout := time.NewTimer(time.Duration(wait) * time.Second)
	defer timeout.Stop()
	for expired := wait == 0; ; {
		changed := s.store.Changed(account)
		page, err := s.store.Events(r.Context(), account, logID, after, afterID, int(limit))
		switch {
		case errors.Is(err, store.ErrUnknownAccount):
			fail(w, http.StatusNotFound, "unknown_account", "No such account.")
			return
		case errors.Is(err, store.ErrPosition):
			answer(w, http.StatusConflict, map[string]any{
				"error":  errorBody{"position_invalid", "The position does not belong to this log."},
				"log_id": page.LogID,
			})
			return
		case err != nil:
			s.internal(w, r, err)
			return
		case len(page.Events) > 0 || expired:
			answer(w, http.StatusOK, page)
			return
		}
		select {
		case <-changed:
		case <-timeout.C:
			expired = true
		case <-r.Context().Done(): // the client is gone
			return
		case <-s.stop.Done():
			w.Header().Set("Connection", "close")
			unavailable(w)
			return
		}
	}
}

// number reads a whole number. A negative default marks a required parameter.
func number(q url.Values, name string, missing, low, high int64) (int64, bool) {
	if !q.Has(name) {
		return missing, missing >= 0
	}
	n, err := strconv.ParseInt(q.Get(name), 10, 64)
	return n, err == nil && low <= n && n <= high
}

var (
	hexHash   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	fromRange = regexp.MustCompile(`^bytes=([0-9]{1,18})-$`)
)

func (s *Server) file(w http.ResponseWriter, r *http.Request, sha string) {
	if !hexHash.MatchString(sha) {
		fail(w, http.StatusNotFound, "unknown_file", "No such file.")
		return
	}
	f, size, err := s.store.OpenFile(r.Context(), sha)
	if errors.Is(err, store.ErrUnknownFile) {
		if err != store.ErrUnknownFile { // known, but lost or damaged
			slog.Error("open stored file", "sha256", sha, "error", err)
		}
		fail(w, http.StatusNotFound, "unknown_file", "No such file.")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer f.Close()

	h, status, start := w.Header(), http.StatusOK, int64(0)
	h.Set("Accept-Ranges", "bytes")
	if m := fromRange.FindStringSubmatch(r.Header.Get("Range")); m != nil {
		start, _ = strconv.ParseInt(m[1], 10, 64)
		if start >= size {
			h.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
			fail(w, http.StatusRequestedRangeNotSatisfiable, "bad_range", "The range starts after the end.")
			return
		}
		status = http.StatusPartialContent
		h.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(size-1, 10)+"/"+strconv.FormatInt(size, 10))
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	h.Set("Content-Type", "application/octet-stream")
	send(w, status, f, size-start)
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func fail(w http.ResponseWriter, status int, code, message string) {
	answer(w, status, map[string]any{"error": errorBody{code, message}})
}

func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2")
	fail(w, http.StatusServiceUnavailable, "unavailable", "The server is stopping.")
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil { // the client is gone
		return
	}
	slog.Error("request failed", "error", err)
	fail(w, http.StatusInternalServerError, "internal", "Internal error.")
}

func answer(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	send(w, status, strings.NewReader(string(body)), int64(len(body)))
}

// send writes in blocks and gives each its own time limit. So a slow client can
// receive a large file, but one that stopped reading does not hold a connection.
func send(w http.ResponseWriter, status int, body io.Reader, size int64) {
	control := http.NewResponseController(w)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	control.SetWriteDeadline(time.Now().Add(writeTimeout))
	w.WriteHeader(status)
	buf := make([]byte, min(size, blockSize))
	for size > 0 {
		n, err := io.ReadFull(body, buf[:min(size, int64(len(buf)))])
		if err != nil {
			slog.Error("read answer", "error", err)
			panic(http.ErrAbortHandler) // never end a short answer normally
		}
		control.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := w.Write(buf[:n]); err != nil {
			return
		}
		size -= int64(n)
	}
}
