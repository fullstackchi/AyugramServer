package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gotd/td/tg"

	"ayugram-server/app"
	"ayugram-server/faketg"
	"ayugram-server/httpapi"
	"ayugram-server/recorder"
	"ayugram-server/store"
)

// stand is the whole chain in front of a client: a fake Telegram in this
// process, and the real program ayugram-server in a process of its own. The
// calls are described in docs/devserver.md.
type stand struct {
	telegram *faketg.Telegram
	person   *faketg.Person
	user     int64
	dcs      []*gate // between the program and Telegram
	client   *gate   // between the client and the program
	data     string

	mu      sync.Mutex // one call at a time
	next    int        // id of the next message
	program *program
}

// The chats have the ids of the protocol fixtures.
var chats = map[string]tg.PeerClass{
	"private":    &tg.PeerUser{UserID: 1000000001},
	"group":      &tg.PeerChat{ChatID: 3000000001},
	"supergroup": &tg.PeerChannel{ChannelID: 2000000001},
	"channel":    &tg.PeerChannel{ChannelID: 2000000002},
}

const (
	phone       = "12025550100"
	maxDocument = 1 << 30 // the fake keeps it in memory
	onlineWait  = time.Minute
	firstID     = 10001
	viewOnce    = 1<<31 - 1
)

func runStand(ctx context.Context, user int64, listen, control, data string, out io.Writer) error {
	data, remove, err := folder(data)
	if err != nil {
		return err
	}
	defer remove()
	telegram, stop := faketg.New(func(err error) { log.Println("fake Telegram:", err) })
	defer stop()
	alice := &tg.User{ID: 1000000001, FirstName: "Alice", LastName: "Example", Username: "alice_example"}
	alice.SetAccessHash(1)
	telegram.Contacts = []*tg.User{alice}
	telegram.Groups = []*tg.Chat{{ID: 3000000001, Title: "Small Group"}}
	person := telegram.Add(phone, user)
	person.Name = "Owner Test"
	telegram.AddChannel(2000000001, func(c *tg.Channel) { c.Title = "Example Group" }, person)
	telegram.AddChannel(2000000002, func(c *tg.Channel) {
		c.Title, c.Username, c.Megagroup, c.Broadcast = "Example News", "example_news", false, true
	}, person)

	s := &stand{telegram: telegram, person: person, user: user, data: data, next: firstID}
	// The fake also tells these addresses to the program, from the same list.
	for i := range telegram.Options.DCList.Options {
		dc := &telegram.Options.DCList.Options[i]
		g, err := openGate("127.0.0.1:0", net.JoinHostPort(dc.IPAddress, strconv.Itoa(dc.Port)))
		if err != nil {
			return err
		}
		defer g.Close()
		dc.IPAddress, dc.Port = "127.0.0.1", g.Addr().(*net.TCPAddr).Port
		s.dcs = append(s.dcs, g)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	inside := free.Addr().String()
	free.Close()
	if s.client, err = openGate(listen, inside); err != nil {
		return err
	}
	defer s.client.Close()
	link, err := s.prepare(ctx)
	if err != nil {
		return err
	}
	c, err := localListener(control)
	if err != nil {
		return err
	}
	defer c.Close()

	if err := s.start(ctx); err != nil {
		return err
	}
	defer func() { s.program.stop() }()
	commands := &http.Server{Handler: s.commands()}
	failed := make(chan error, 1)
	go func() { failed <- commands.Serve(c) }()
	defer func() {
		commands.Close()
		s.mu.Lock() // no call starts the program again
	}()
	fmt.Fprintf(out, "%s\ncommands: http://%s\n", link, c.Addr())
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return err
	}
}

func localListener(address string) (net.Listener, error) {
	a, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		return nil, err
	}
	if !a.IP.IsLoopback() {
		return nil, fmt.Errorf("%s: commands are accepted only on 127.0.0.1", address)
	}
	return net.ListenTCP("tcp", a)
}

// prepare logs the account in and creates the link.
func (s *stand) prepare(ctx context.Context) (link string, err error) {
	db, err := store.Open(s.data)
	if err != nil {
		return "", err
	}
	defer db.Close()
	if old, err := db.Accounts(ctx); err != nil {
		return "", err
	} else if len(old) > 0 {
		return "", errors.New("-telegram needs an empty data folder, because the fake Telegram forgets everything when it ends")
	}
	answers := []string{phone, loginCode}
	_, err = recorder.Login(ctx, db, recorder.LoginOptions{APIID: 11, APIHash: faketg.APIHash, Version: app.Version, Telegram: s.telegram.Options}, recorder.Terminal{
		Say: func(string) {},
		Ask: func(_ context.Context, question string, _ bool) (string, error) {
			if len(answers) == 0 {
				return "", fmt.Errorf("unexpected question: %s", question)
			}
			a := answers[0]
			answers = answers[1:]
			return a, nil
		},
	})
	if err != nil {
		return "", err
	}
	_, pin, err := httpapi.Certificate(s.data)
	if err != nil {
		return "", err
	}
	return (&dev{store: db}).link(ctx, filepath.Join(s.data, "link.txt"), s.client.Addr().String(), pin)
}

const loginCode = "12345" // faketg gives it to everybody

const telegramVariable = "AYUGRAM_DEVSERVER_TELEGRAM"

// beTheProgram turns this process into the real program ayugram-server if a
// stand has started it. Only its Telegram is a fake.
func beTheProgram() {
	address := os.Getenv(telegramVariable)
	if address == "" {
		return
	}
	options, err := faketg.Reach(address)
	if err != nil {
		log.Fatal(err)
	}
	go func() { // the stand has ended, however it happened
		io.Copy(io.Discard, os.Stdin)
		os.Exit(1)
	}()
	os.Exit(app.Main(os.Args[1:], options))
}

type program struct {
	process *os.Process
	ended   chan struct{}
	stopped bool
}

// stop kills the program, like a power failure.
func (p *program) stop() {
	p.stopped = true
	p.process.Kill()
	<-p.ended
}

// start starts the program and waits until it receives the news.
func (s *stand) start(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(self, "run", "-data", s.data, "-listen", s.client.target)
	c.Env = append(os.Environ(), telegramVariable+"="+s.telegram.Address())
	c.Stdout, c.Stderr = os.Stderr, os.Stderr
	if _, err := c.StdinPipe(); err != nil {
		return err
	}
	s.telegram.Forget()
	if err := c.Start(); err != nil {
		return err
	}
	p := &program{process: c.Process, ended: make(chan struct{})}
	s.program = p
	go func() {
		c.Wait()
		close(p.ended)
	}()
	if err := s.online(ctx); err != nil {
		p.stop()
		return err
	}
	return nil
}

func (s *stand) online(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, onlineWait)
	defer cancel()
	for !s.telegram.Follows(s.user) {
		select {
		case <-ctx.Done():
			return errors.New("the program does not connect to the fake Telegram")
		case <-s.program.ended:
			return errors.New("the program has ended")
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

func (s *stand) commands() http.Handler {
	mux := http.NewServeMux()
	for name, fn := range map[string]func(context.Context, url.Values) (any, error){
		"send": s.send, "edit": s.edit, "delete": s.delete, "open": s.open, "cut": s.cut, "viewers": s.viewers,
		"break": func(context.Context, url.Values) (any, error) {
			for _, g := range s.dcs {
				g.close(true)
			}
			return nil, nil
		},
		"restore": func(ctx context.Context, _ url.Values) (any, error) {
			s.telegram.Lose()
			for _, g := range s.dcs {
				g.close(false)
			}
			return nil, s.online(ctx)
		},
		"restart": func(ctx context.Context, _ url.Values) (any, error) {
			s.program.stop()
			return nil, s.start(ctx)
		},
	} {
		mux.HandleFunc("POST /"+name, func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			err := r.ParseForm()
			var out any
			if err == nil {
				s.telegram.Together(func() { out, err = fn(context.WithoutCancel(r.Context()), r.Form) })
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if out == nil {
				out = struct{}{}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(out)
		})
	}
	return mux
}

// number reads a parameter that may be missing.
func number(q url.Values, name string, missing, least, most int64) (int64, error) {
	text := q.Get(name)
	if text == "" {
		return missing, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < least || n > most {
		return 0, fmt.Errorf("%s is a number from %d to %d", name, least, most)
	}
	return n, nil
}

// known refuses misspelled parameters.
func known(q url.Values, names ...string) error {
	allowed := map[string]bool{}
	for _, n := range names {
		allowed[n] = true
	}
	for n := range q {
		if !allowed[n] {
			return fmt.Errorf("unknown parameter %q", n)
		}
	}
	return nil
}

type sent struct {
	Chat   string `json:"chat"`
	ID     int    `json:"id"`
	Count  int    `json:"count"`
	Size   int    `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

func (s *stand) send(_ context.Context, q url.Values) (any, error) {
	if err := known(q, "chat", "id", "count", "text", "media", "size", "timer"); err != nil {
		return nil, err
	}
	peer, err := chat(q)
	if err != nil {
		return nil, err
	}
	id, err1 := number(q, "id", int64(s.next), 1, 1<<30)
	count, err2 := number(q, "count", 1, 1, 10000)
	timer, err3 := number(q, "timer", 0, 1, 1<<30)
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	out := sent{Chat: q.Get("chat"), ID: int(id), Count: int(count)}
	for i := range int(count) {
		if s.message(peer, out.ID+i) != nil {
			return nil, fmt.Errorf("there is a message %d already", out.ID+i)
		}
	}
	// Several messages share one file.
	media, content, err := s.media(q, id)
	if err != nil {
		return nil, err
	}
	if media != nil {
		sum := sha256.Sum256(content)
		out.Size, out.SHA256 = len(content), hex.EncodeToString(sum[:])
	}
	for i := range int(count) {
		m := &tg.Message{ID: out.ID + i, PeerID: peer, Date: int(time.Now().Unix()), Message: q.Get("text")}
		if m.Message == "" && media == nil {
			m.Message = fmt.Sprint("Message ", m.ID)
		}
		if q.Get("chat") == "channel" {
			m.Post = true
		} else if q.Get("chat") != "private" {
			m.SetFromID(chats["private"])
		}
		if media != nil {
			m.SetMedia(media)
		}
		if timer != 0 {
			m.SetTTLPeriod(int(timer))
		}
		s.happen(peer, 'n', m.ID, m)
	}
	s.next = max(s.next, out.ID+out.Count)
	return out, nil
}

func chat(q url.Values) (tg.PeerClass, error) {
	peer := chats[q.Get("chat")]
	if peer == nil {
		return nil, errors.New("chat is private, group, supergroup or channel")
	}
	return peer, nil
}

func (s *stand) happen(peer tg.PeerClass, kind byte, id int, m *tg.Message) {
	if c, ok := peer.(*tg.PeerChannel); ok {
		s.telegram.HappenIn(c.ChannelID, kind, id, m)
		return
	}
	s.telegram.Happen(s.person, kind, id, m)
}

// message returns a message, or nil. Private chats and small groups share
// their numbers.
func (s *stand) message(peer tg.PeerClass, id int) *tg.Message {
	s.telegram.Mu.Lock()
	defer s.telegram.Mu.Unlock()
	if c, ok := peer.(*tg.PeerChannel); ok {
		return s.telegram.Channels[c.ChannelID].Messages[id]
	}
	return s.person.Box.Messages[id]
}

func (s *stand) media(q url.Values, id int64) (tg.MessageMediaClass, []byte, error) {
	kind := q.Get("media")
	if q.Has("size") && kind != "voice" && kind != "document" {
		return nil, nil, errors.New("only a voice message and a document have a size")
	}
	size, err := number(q, "size", 100<<10, 1, maxDocument)
	if err != nil {
		return nil, nil, err
	}
	content := func() []byte {
		b := make([]byte, size)
		rand.NewChaCha8([32]byte{byte(id), byte(id >> 8), byte(id >> 16), byte(id >> 24)}).Read(b)
		return b
	}
	switch kind {
	case "":
		return nil, nil, nil
	case "photo", "once":
		b := picture(id)
		ttl := 0
		if kind == "once" {
			ttl = viewOnce
		}
		return s.telegram.Photo(id, b, 2, ttl), b, nil
	case "voice":
		b := content()
		m := s.telegram.Document(id, b, 2)
		m.Voice = true
		voice := &tg.DocumentAttributeAudio{Voice: true, Duration: 5}
		voice.SetWaveform(bytes.Repeat([]byte{0x1f, 0x83, 0x5a, 0xc7}, 15))
		d := m.Document.(*tg.Document)
		d.MimeType, d.Attributes = "audio/ogg", []tg.DocumentAttributeClass{voice}
		return m, b, nil
	case "document":
		b := content()
		m := s.telegram.Document(id, b, 4) // another data centre
		d := m.Document.(*tg.Document)
		d.MimeType = "application/octet-stream"
		d.Attributes = []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: fmt.Sprintf("document-%d.bin", id)}}
		return m, b, nil
	}
	return nil, nil, errors.New("media is photo, once, voice or document")
}

// picture is a different one for each id.
func picture(id int64) []byte {
	m := image.NewRGBA(image.Rect(0, 0, 800, 600))
	for y := range 600 {
		for x := range 800 {
			m.Set(x, y, color.RGBA{uint8(x * 255 / 800), uint8(y * 255 / 600), uint8(id * 37), 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, nil); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// existing finds the messages of a call.
func (s *stand) existing(q url.Values) (peer tg.PeerClass, list []*tg.Message, err error) {
	if peer, err = chat(q); err != nil {
		return nil, nil, err
	}
	if !q.Has("id") {
		return nil, nil, errors.New("id is missing")
	}
	id, err1 := number(q, "id", 0, 1, 1<<30)
	count, err2 := number(q, "count", 1, 1, 10000)
	if err := errors.Join(err1, err2); err != nil {
		return nil, nil, err
	}
	for i := range int(count) {
		m := s.message(peer, int(id)+i)
		if m == nil || m.PeerID.String() != peer.String() {
			return nil, nil, fmt.Errorf("there is no message %d in this chat", int(id)+i)
		}
		list = append(list, m)
	}
	return peer, list, nil
}

func (s *stand) edit(_ context.Context, q url.Values) (any, error) {
	if err := known(q, "chat", "id", "count", "text"); err != nil {
		return nil, err
	}
	peer, list, err := s.existing(q)
	if err != nil {
		return nil, err
	}
	if q.Get("text") == "" {
		return nil, errors.New("text is missing")
	}
	for _, old := range list {
		m := *old
		m.Message = q.Get("text")
		m.SetEditDate(max(int(time.Now().Unix()), old.EditDate+1)) // two edits in one second
		s.happen(peer, 'e', m.ID, &m)
	}
	return nil, nil
}

func (s *stand) delete(_ context.Context, q url.Values) (any, error) {
	if err := known(q, "chat", "id", "count"); err != nil {
		return nil, err
	}
	peer, list, err := s.existing(q)
	if err != nil {
		return nil, err
	}
	for _, m := range list {
		s.happen(peer, 'd', m.ID, nil)
	}
	return nil, nil
}

// open is what happens after the owner has looked at a view-once photo on
// another device.
func (s *stand) open(_ context.Context, q url.Values) (any, error) {
	if err := known(q, "chat", "id"); err != nil {
		return nil, err
	}
	peer, list, err := s.existing(q)
	if err != nil {
		return nil, err
	}
	if _, ok := peer.(*tg.PeerUser); !ok {
		return nil, errors.New("only in the private chat")
	}
	s.happen(peer, 'r', list[0].ID, nil)
	return nil, nil
}

// viewers publishes who viewed a story, exactly as given.
func (s *stand) viewers(ctx context.Context, q url.Values) (any, error) {
	if err := known(q, "story", "viewers"); err != nil {
		return nil, err
	}
	story, err := number(q, "story", 0, 1, 1<<30)
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(q.Get("viewers")), &list); err != nil || story == 0 || len(list) == 0 || len(list) > 500 {
		return nil, errors.New("story is a number, and viewers a JSON list with 1 to 500 entries")
	}
	event, err := json.Marshal(map[string]any{"type": "story_viewers", "story_id": story, "viewers": list})
	if err != nil {
		return nil, err
	}
	db, err := store.Open(s.data)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PublishRaw(s.user, event) }); err != nil {
		return nil, err
	}
	// The program does not notice what another process publishes. A client that
	// waits for news asks again when its connection breaks.
	s.client.close(true)
	s.client.close(false)
	return nil, nil
}

func (s *stand) cut(_ context.Context, q url.Values) (any, error) {
	if err := known(q, "bytes"); err != nil {
		return nil, err
	}
	n, err := number(q, "bytes", 0, 0, 1<<40)
	if err == nil {
		s.client.cut(n)
	}
	return nil, err
}
