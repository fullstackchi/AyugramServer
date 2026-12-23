// Command devserver serves the protocol fixtures with the real storage and
// HTTPS code. It is only for testing clients.
//
// It prints the connection link. While it runs, it accepts commands on a local
// HTTP port:
//
//	curl -X POST http://127.0.0.1:8444/publish      one more event
//	curl -X POST http://127.0.0.1:8444/publish -d '{"type":"deleted",...}'
//	curl -X POST http://127.0.0.1:8444/new-log      new log_id, fixtures again
//	curl -X POST http://127.0.0.1:8444/cut?files=2  break the next 2 file answers
//	                                                in the middle
//
// With -telegram it does something else: it runs the real program against a
// fake Telegram, see telegram.go and docs/devserver.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ayugram-server/httpapi"
	"ayugram-server/store"
	"ayugram-server/wire"
)

func main() {
	fixtures := flag.String("fixtures", "docs/protocol-fixtures", "folder with the fixtures")
	listen := flag.String("listen", "127.0.0.1:8443", "address for clients")
	control := flag.String("control", "127.0.0.1:8444", "local address for commands")
	data := flag.String("data", "", "folder that keeps data and link between runs (default: a new temporary one)")
	telegram := flag.Bool("telegram", false, "run the real program against a fake Telegram, without the fixtures")
	user := flag.Int64("user", 1000000099, "with -telegram: user id of the account")
	beTheProgram()
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	var err error
	if *telegram {
		err = runStand(ctx, *user, *listen, *control, *data, os.Stdout)
	} else {
		err = run(ctx, *fixtures, *listen, *control, *data, os.Stdout)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// folder creates a temporary data folder if none was chosen.
func folder(data string) (string, func(), error) {
	if data != "" {
		return data, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "ayugram-devserver-")
	return dir, func() { os.RemoveAll(dir) }, err
}

type dev struct {
	store    *store.Store
	accounts []store.Account
	events   []json.RawMessage
	owner    int64        // the account of the events
	cut      atomic.Int64 // file answers still to break
	next     atomic.Int64 // id of the next generated message
}

func run(ctx context.Context, fixtures, listen, control, data string, out io.Writer) error {
	data, remove, err := folder(data)
	if err != nil {
		return err
	}
	defer remove()
	s, err := store.Open(data)
	if err != nil {
		return err
	}
	defer s.Close()
	d := &dev{store: s}
	d.next.Store(time.Now().Unix() % 1e9) // not used before in the same folder
	if err := d.read(fixtures); err != nil {
		return fmt.Errorf("fixtures: %w", err)
	}
	if old, err := s.Accounts(ctx); err != nil {
		return err
	} else if len(old) == 0 {
		if err := d.addFiles(ctx, filepath.Join(fixtures, "files")); err != nil {
			return err
		}
		if err := s.Update(ctx, d.load); err != nil {
			return err
		}
	}

	cert, pin, err := httpapi.Certificate(data)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer l.Close()
	link, err := d.link(ctx, filepath.Join(data, "link.txt"), l.Addr().String(), pin)
	if err != nil {
		return err
	}
	c, err := net.Listen("tcp", control)
	if err != nil {
		return err
	}
	commands := &http.Server{Handler: d.commands()}
	go commands.Serve(c)
	defer commands.Close()

	api := httpapi.New(s, cert, "dev")
	api.Handler = d.breakFiles(api.Handler)
	fmt.Fprintf(out, "%s\ncommands: http://%s\n", link, c.Addr())
	return api.Serve(ctx, l)
}

func (d *dev) read(dir string) error {
	info, err := os.ReadFile(filepath.Join(dir, "server-info.json"))
	if err != nil {
		return err
	}
	var server struct{ Accounts []store.Account }
	if err := json.Unmarshal(info, &server); err != nil {
		return err
	}
	if d.accounts = server.Accounts; len(d.accounts) == 0 {
		return errors.New("no accounts")
	}
	d.owner = d.accounts[0].UserID

	names, err := filepath.Glob(filepath.Join(dir, "events-*.json"))
	if err != nil {
		return err
	}
	bySeq := map[int]json.RawMessage{}
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		var page struct{ Events []json.RawMessage }
		if err := json.Unmarshal(b, &page); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, e := range page.Events {
			var head struct{ Seq int }
			if err := json.Unmarshal(e, &head); err != nil {
				return err
			}
			bySeq[head.Seq] = e
		}
	}
	for seq := 1; seq <= len(bySeq); seq++ {
		if bySeq[seq] == nil {
			return fmt.Errorf("event %d is missing", seq)
		}
		d.events = append(d.events, bySeq[seq])
	}
	return nil
}

func (d *dev) addFiles(ctx context.Context, dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			return err
		}
		tmp := filepath.Join(d.store.TempDir(), f.Name())
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		if sha, err := d.store.AddFile(ctx, tmp); err != nil || sha != f.Name() {
			return errors.Join(fmt.Errorf("file %s has another hash", f.Name()), err)
		}
	}
	return nil
}

// load creates the accounts, with new logs, and publishes all fixtures.
func (d *dev) load(tx *store.Tx) error {
	for _, a := range d.accounts {
		if err := errors.Join(tx.RemoveAccount(a.UserID), tx.PutAccount(a.UserID, a.Name, a.State)); err != nil {
			return err
		}
	}
	for _, e := range d.events {
		if err := tx.PublishRaw(d.owner, e); err != nil {
			return err
		}
	}
	return nil
}

// link keeps the link in the data folder. The real server never stores it.
func (d *dev) link(ctx context.Context, path, addr string, pin [32]byte) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		return "", err
	}
	if b, err := os.ReadFile(path); err == nil {
		if l, err := wire.ParseLink(string(b)); err == nil && l.Pin == pin {
			l, err = wire.NewLink(host, number, pin, l.Token)
			return l.String(), err
		}
	}
	var token [32]byte
	err = d.store.Update(ctx, func(tx *store.Tx) (err error) {
		token, err = tx.AddDevice("example-laptop")
		return err
	})
	if err != nil {
		return "", err
	}
	l, err := wire.NewLink(host, number, pin, token)
	if err != nil {
		return "", err
	}
	return l.String(), os.WriteFile(path, []byte(l.String()), 0o600)
}

func (d *dev) commands() http.Handler {
	mux := http.NewServeMux()
	handle := func(name string, fn func(*http.Request) error) {
		mux.HandleFunc("POST /"+name, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(r); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			fmt.Fprintln(w, "ok")
		})
	}
	handle("publish", func(r *http.Request) error {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return err
		}
		if len(body) == 0 {
			body = d.example()
		}
		return d.store.Update(r.Context(), func(tx *store.Tx) error { return tx.PublishRaw(d.owner, body) })
	})
	handle("new-log", func(r *http.Request) error { return d.store.Update(r.Context(), d.load) })
	handle("cut", func(r *http.Request) error {
		n, err := strconv.ParseInt(r.URL.Query().Get("files"), 10, 64)
		if err != nil || n < 0 {
			return errors.New("use /cut?files=N")
		}
		d.cut.Store(n)
		return nil
	})
	return mux
}

func (d *dev) example() []byte {
	now, bob := time.Now().Unix(), wire.Peer{Type: wire.User, ID: 1000000002, Name: "Bob Sample"}
	id := int(d.next.Add(1))
	b, _ := json.Marshal(wire.Event{Type: wire.Deleted, DeletedAt: now, Message: &wire.Message{
		Chat: bob, From: bob, ID: id, Date: now - 60, Text: fmt.Sprintf("Published while running, message %d", id)}})
	return b
}

// breakFiles cuts the connection after half of a file, as often as asked.
func (d *dev) breakFiles(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/files/") {
			w = &halfWriter{ResponseWriter: w, dev: d}
		}
		next.ServeHTTP(w, r)
	})
}

type halfWriter struct {
	http.ResponseWriter
	dev  *dev
	cut  bool
	left int64
}

func (w *halfWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *halfWriter) WriteHeader(status int) {
	if slices.Contains([]int{200, 206}, status) && w.dev.cut.Add(-1) >= 0 {
		size, _ := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
		w.cut, w.left = true, size/2
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *halfWriter) Write(b []byte) (int, error) {
	if !w.cut || int64(len(b)) <= w.left {
		w.left -= int64(len(b))
		return w.ResponseWriter.Write(b)
	}
	w.ResponseWriter.Write(b[:w.left])
	http.NewResponseController(w.ResponseWriter).Flush()
	panic(http.ErrAbortHandler)
}
