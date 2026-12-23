// Package faketg is a small Telegram for tests: accounts, chats with their
// update logs, files and logins, reached through real connections and
// encryption. It must never become part of the program ayugram-server.
package faketg

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"
)

// fake is a small Telegram: accounts, chats with their update logs, files and
// logins, reached through real connections and encryption.
type Telegram struct {
	report  func(error)
	Cluster *cluster.Cluster
	servers map[int]*tgtest.Server
	Options telegram.Options

	Mu       sync.Mutex
	People   map[string]*Person // by phone number
	Logins   map[[8]byte]*Person
	Channels map[int64]*Channel
	Files    map[int64]*File
	Calls    []Call
	fail     map[string][]error // answers for the next calls of a method
	Before   func(method string)
	Hold     map[string]chan struct{} // calls of a method wait until it is closed
	Contacts []*tg.User               // other people, whom every person knows
	Groups   []*tg.Chat               // small groups of every person
	exported map[string]*Person
	OnFile   func(id int64)
	Slow     map[int64]chan struct{}      // downloads of a file wait until it is closed
	packs    map[*Person][]tg.UpdateClass // not nil while Together runs
	step     int                          // state of the running login
}

type Call struct {
	Method string
	At     time.Time
	dc     int
}

type Person struct {
	id       int64
	Name     string
	Home     int // data centre
	Code     string
	password string
	hint     string
	Sent     []tg.AuthSentCodeClass // answers to sendCode and resendCode, in order; the last one repeats
	SignUp   bool
	algo     *tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow
	verifier *big.Int
	srpB     *big.Int // our secret

	Box      Box
	channels []int64 // memberships

	Server  *tgtest.Server // where updates go, nil while offline
	Session tgtest.Session
	Quiet   bool             // updates are not pushed, as if they were lost
	Missed  []tg.UpdateClass // the ones not pushed; Telegram may repeat them in the same session
	Frozen  bool
	online  bool // it asked for the news since its last visit

	Stories []*Story // the oldest first
}

// Story is a story on a person's profile.
type Story struct {
	ID              int
	Posted, Expires time.Time
	Viewers         []*tg.StoryView // the newest first
}

func (s *Story) item() *tg.StoryItem {
	return &tg.StoryItem{ID: s.ID, Date: int(s.Posted.Unix()), ExpireDate: int(s.Expires.Unix()), Media: &tg.MessageMediaEmpty{}}
}

// Post publishes a story and tells the person's sessions.
func (f *Telegram) Post(p *Person, s *Story) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	p.Stories = append(p.Stories, s)
	f.Push(p, &tg.UpdateStory{Peer: &tg.PeerUser{UserID: p.id}, Story: s.item()})
}

// Box is a chat history with its log.
type Box struct {
	pts      int
	Messages map[int]*tg.Message
	log      []Change
}

type Change struct {
	pts  int
	kind byte // n new, e edited, d deleted, r contents read
	id   int
	date int
}

type Channel struct {
	Box
	info    *tg.Channel
	TooLong bool // the next difference is refused
	Changed time.Time
}

type File struct {
	content   []byte
	dc        int
	Reference []byte
	UrgentCut int // break the connection once after this offset
}

// New starts a fake Telegram. report gets everything that it does not
// understand. The returned function stops it.
func New(report func(error)) (f *Telegram, stop func()) {
	f = &Telegram{
		report: report, servers: map[int]*tgtest.Server{}, People: map[string]*Person{}, Logins: map[[8]byte]*Person{},
		Channels: map[int64]*Channel{}, Files: map[int64]*File{}, fail: map[string][]error{}, Hold: map[string]chan struct{}{}, exported: map[string]*Person{},
	}
	alice := &tg.User{ID: Alice, FirstName: "Alice", LastName: "Smith", Username: "alice"}
	alice.SetAccessHash(55)
	robot := &tg.User{ID: Bot, FirstName: "Robot", Bot: true}
	robot.SetAccessHash(66)
	robot.SetBotInfoVersion(1)
	f.Contacts = []*tg.User{alice, robot}
	f.Groups = []*tg.Chat{{ID: 70, Title: "Family"}}
	f.Cluster = cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	for _, dc := range []int{1, 2, 4} {
		f.servers[dc], _ = f.Cluster.DC(dc, fmt.Sprint("dc", dc))
	}
	f.register()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		// tgtest ends for ever when a connection closes before its first bytes.
		if err := f.Cluster.Up(ctx); ctx.Err() == nil {
			report(fmt.Errorf("the fake Telegram has stopped: %w", err))
		}
	}()
	select {
	case <-f.Cluster.Ready():
	case <-done:
		panic("the fake Telegram did not start")
	}
	f.Options = telegram.Options{PublicKeys: f.Cluster.Keys(), DCList: f.Cluster.List(), Resolver: f.Cluster.Resolver(), DC: 2}
	return f, func() { cancel(); <-done }
}

// address says how another process reaches the fake.
type address struct {
	Servers []tg.DCOption
	Keys    []*rsa.PublicKey
}

func (f *Telegram) Address() string {
	a := address{Servers: f.Options.DCList.Options}
	for _, k := range f.Options.PublicKeys {
		a.Keys = append(a.Keys, k.RSA)
	}
	b, err := json.Marshal(a)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Reach returns the options for a program that gets the Address of a fake.
func Reach(text string) (telegram.Options, error) {
	var a address
	err := json.Unmarshal([]byte(text), &a)
	o := telegram.Options{DC: 2, DCList: dcs.List{Options: a.Servers}, Resolver: dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate})}
	for _, k := range a.Keys {
		o.PublicKeys = append(o.PublicKeys, exchange.PublicKey{RSA: k})
	}
	return o, err
}

func (f *Telegram) Count(method string) (n int) { return len(f.Times(method)) }

// Home returns the data centre to which a person is connected.
func (f *Telegram) Home(id int64) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, p := range f.People {
		for dc, server := range f.servers {
			if p.id == id && p.Server == server {
				return dc
			}
		}
	}
	return 0
}

// Follows tells whether the program receives the news of a person.
func (f *Telegram) Follows(id int64) bool {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, p := range f.People {
		if p.id == id {
			return p.online && p.Server != nil
		}
	}
	return false
}

// Forget is for a start of the program: nobody is online.
func (f *Telegram) Forget() {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, p := range f.People {
		p.online = false
	}
}

// Lose is for a connection that was broken for a while: everybody is offline,
// and Telegram announces a new session when they come back. Without that, real
// Telegram would repeat what they missed, and tgtest cannot do it.
func (f *Telegram) Lose() {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, p := range f.People {
		if p.Server != nil {
			p.Server.ForgetSession(p.Session)
		}
		p.Server, p.online = nil, false
	}
}

func (f *Telegram) Times(method string) (list []time.Time) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, c := range f.Calls {
		if c.Method == method {
			list = append(list, c.At)
		}
	}
	return list
}

func (f *Telegram) FailNext(method string, errs ...error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.fail[method] = append(f.fail[method], errs...)
}

func rpc(code int, message string) error { return tgerr.New(code, message) }

type request struct {
	*tgtest.Request
	server *tgtest.Server
	who    *Person
}

// on registers a method. Handlers run while f.mu is locked.
func on[R any, P interface {
	*R
	bin.Object
	TypeName() string
}](f *Telegram, free bool, handle func(r *request, in P) (bin.Encoder, error)) {
	var zero P = new(R)
	id := any(zero).(interface{ TypeID() uint32 }).TypeID()
	f.Cluster.Common().HandleFunc(id, func(server *tgtest.Server, req *tgtest.Request) error {
		in := P(new(R))
		if err := in.Decode(req.Buf); err != nil {
			f.report(err)
			return err
		}
		f.Mu.Lock()
		method := in.TypeName()
		f.Calls = append(f.Calls, Call{method, time.Now(), req.DC})
		before, hold := f.Before, f.Hold[method]
		f.Mu.Unlock()
		if before != nil {
			before(method)
		}
		answer := func() error {
			f.Mu.Lock()
			var out bin.Encoder
			r := &request{req, server, f.Logins[req.Session.AuthKey.ID]}
			var err error
			if q := f.fail[method]; len(q) > 0 {
				err, f.fail[method] = q[0], q[1:]
			}
			if err == nil && !free && r.who == nil {
				err = rpc(401, "AUTH_KEY_UNREGISTERED")
			}
			if err == nil {
				out, err = handle(r, in)
			}
			f.Mu.Unlock()
			if e, ok := tgerr.As(err); ok {
				return server.SendErr(req, e)
			}
			if err != nil { // breaks the connection
				return err
			}
			return server.SendResult(req, out)
		}
		if in, ok := any(in).(*tg.UploadGetFileRequest); ok {
			id := fileID(in.Location)
			f.Mu.Lock()
			if f.OnFile != nil {
				f.OnFile(id)
			}
			if hold == nil {
				hold = f.Slow[id]
			}
			f.Mu.Unlock()
		}
		if hold != nil {
			go func() { <-hold; answer() }()
			return nil
		}
		return answer()
	})
}

func fileID(l tg.InputFileLocationClass) int64 {
	switch l := l.(type) {
	case *tg.InputPhotoFileLocation:
		return l.ID
	case *tg.InputDocumentFileLocation:
		return l.ID
	}
	return 0
}

func (f *Telegram) byPhone(phone string) (*Person, error) {
	p := f.People[strings.Trim(phone, "+ ")]
	if p == nil {
		return nil, rpc(400, "PHONE_NUMBER_INVALID")
	}
	return p, nil
}

// ViewersPeriod is how long the viewers of a story are named after its end.
const ViewersPeriod = 24 * time.Hour

// CodeHash belongs to every login code.
const CodeHash = "phone-code-hash"

func (f *Telegram) authorize(r *request, p *Person) (bin.Encoder, error) {
	if p.SignUp {
		return &tg.AuthAuthorizationSignUpRequired{}, nil
	}
	if p.password != "" {
		f.exported["password"+string(r.Session.AuthKey.ID[:])] = p
		return nil, rpc(401, "SESSION_PASSWORD_NEEDED")
	}
	f.Logins[r.Session.AuthKey.ID] = p
	return &tg.AuthAuthorization{User: p.user(true)}, nil
}

func (f *Telegram) nextCode(p *Person) (bin.Encoder, error) {
	if len(p.Sent) == 0 {
		return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{Length: 5}, PhoneCodeHash: CodeHash}, nil
	}
	a := p.Sent[min(f.step, len(p.Sent)-1)]
	f.step++
	return a, nil
}

func (f *Telegram) register() {
	// Calls that the fake does not know are recorded too, for checkCalls.
	f.Cluster.Common().Fallback(tgtest.HandlerFunc(func(server *tgtest.Server, req *tgtest.Request) error {
		id, _ := req.Buf.PeekID()
		name, _, _ := strings.Cut(tg.TypesMap()[id], "#")
		f.Mu.Lock()
		f.Calls = append(f.Calls, Call{fmt.Sprintf("%s (%#x)", name, id), time.Now(), req.DC})
		f.Mu.Unlock()
		return server.SendErr(req, tgerr.New(400, "METHOD_UNKNOWN"))
	}))
	on(f, true, func(r *request, in *tg.AuthSendCodeRequest) (bin.Encoder, error) {
		p, err := f.byPhone(in.PhoneNumber)
		if err != nil {
			return nil, err
		}
		if in.APIID != 11 || in.APIHash != APIHash {
			return nil, rpc(400, "API_ID_INVALID")
		}
		if p.Home != r.DC {
			return nil, rpc(303, fmt.Sprint("PHONE_MIGRATE_", p.Home))
		}
		return f.nextCode(p)
	})
	on(f, true, func(r *request, in *tg.AuthResendCodeRequest) (bin.Encoder, error) {
		p, err := f.byPhone(in.PhoneNumber)
		if err != nil {
			return nil, err
		}
		return f.nextCode(p)
	})
	on(f, true, func(r *request, in *tg.AuthResetLoginEmailRequest) (bin.Encoder, error) {
		p, err := f.byPhone(in.PhoneNumber)
		if err != nil {
			return nil, err
		}
		return f.nextCode(p)
	})
	on(f, true, func(r *request, in *tg.AuthSignInRequest) (bin.Encoder, error) {
		p, err := f.byPhone(in.PhoneNumber)
		if err != nil {
			return nil, err
		}
		code := in.PhoneCode
		if e, ok := in.EmailVerification.(*tg.EmailVerificationCode); ok {
			code = e.Code
		}
		if in.PhoneCodeHash != CodeHash || code != p.Code {
			return nil, rpc(400, "PHONE_CODE_INVALID")
		}
		return f.authorize(r, p)
	})
	on(f, true, func(r *request, in *tg.AccountSendVerifyEmailCodeRequest) (bin.Encoder, error) {
		return &tg.AccountSentEmailCode{EmailPattern: "a***@example.com", Length: 6}, nil
	})
	on(f, true, func(r *request, in *tg.AccountVerifyEmailRequest) (bin.Encoder, error) {
		if v, ok := in.Verification.(*tg.EmailVerificationCode); !ok || v.Code != "654321" {
			return nil, rpc(400, "CODE_INVALID")
		}
		return &tg.AccountEmailVerifiedLogin{Email: "a@example.com", SentCode: &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{Length: 5}, PhoneCodeHash: CodeHash}}, nil
	})
	on(f, true, func(r *request, in *tg.AccountGetPasswordRequest) (bin.Encoder, error) {
		p := f.exported["password"+string(r.Session.AuthKey.ID[:])]
		if p == nil {
			return nil, rpc(401, "AUTH_KEY_UNREGISTERED")
		}
		return p.passwordParameters(), nil
	})
	on(f, true, func(r *request, in *tg.AuthCheckPasswordRequest) (bin.Encoder, error) {
		p := f.exported["password"+string(r.Session.AuthKey.ID[:])]
		answer, ok := in.Password.(*tg.InputCheckPasswordSRP)
		if p == nil || !ok || !p.check(answer) {
			return nil, rpc(400, "PASSWORD_HASH_INVALID")
		}
		f.Logins[r.Session.AuthKey.ID] = p
		return &tg.AuthAuthorization{User: p.user(true)}, nil
	})
	on(f, true, func(r *request, in *tg.AuthLogOutRequest) (bin.Encoder, error) {
		if r.who != nil {
			r.who.online = false
		}
		delete(f.Logins, r.Session.AuthKey.ID)
		return &tg.AuthLoggedOut{}, nil
	})
	on(f, false, func(r *request, in *tg.AuthExportAuthorizationRequest) (bin.Encoder, error) {
		b := make([]byte, 16)
		rand.Read(b)
		f.exported[string(b)] = r.who
		return &tg.AuthExportedAuthorization{ID: r.who.id, Bytes: b}, nil
	})
	on(f, true, func(r *request, in *tg.AuthImportAuthorizationRequest) (bin.Encoder, error) {
		p := f.exported[string(in.Bytes)]
		if p == nil {
			return nil, rpc(400, "AUTH_BYTES_INVALID")
		}
		f.Logins[r.Session.AuthKey.ID] = p
		return &tg.AuthAuthorization{User: p.user(true)}, nil
	})

	f.Cluster.Common().HandleFunc(tg.UsersGetUsersRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		f.Mu.Lock()
		p := f.Logins[req.Session.AuthKey.ID]
		f.Calls = append(f.Calls, Call{"users.getUsers", time.Now(), req.DC})
		if p != nil && p.Home == req.DC {
			p.Server, p.Session = server, req.Session
		}
		f.Mu.Unlock()
		if p == nil {
			return server.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
		}
		return server.SendVector(req, p.user(true))
	})
	on(f, false, func(r *request, in *tg.HelpGetAppConfigRequest) (bin.Encoder, error) {
		config := &tg.JSONObject{Value: []tg.JSONObjectValue{{Key: "test", Value: &tg.JSONBool{Value: true}},
			{Key: "story_viewers_expire_period", Value: &tg.JSONNumber{Value: ViewersPeriod.Seconds()}}}}
		if r.who.Frozen {
			config.Value = append(config.Value,
				tg.JSONObjectValue{Key: "freeze_since_date", Value: &tg.JSONNumber{Value: 1700000000}},
				tg.JSONObjectValue{Key: "freeze_until_date", Value: &tg.JSONNumber{Value: 1800000000}},
				tg.JSONObjectValue{Key: "freeze_appeal_url", Value: &tg.JSONString{Value: "https://t.me/spambot"}})
		}
		return &tg.HelpAppConfig{Hash: 1, Config: config}, nil
	})
	on(f, false, func(r *request, in *tg.StoriesGetPeerStoriesRequest) (bin.Encoder, error) {
		if _, ok := in.Peer.(*tg.InputPeerSelf); !ok {
			return nil, rpc(400, "PEER_ID_INVALID")
		}
		out := &tg.StoriesPeerStories{Stories: tg.PeerStories{Peer: &tg.PeerUser{UserID: r.who.id}}}
		for _, s := range r.who.Stories {
			if time.Now().Before(s.Expires) {
				out.Stories.Stories = append(out.Stories.Stories, s.item())
			}
		}
		return out, nil
	})
	on(f, false, func(r *request, in *tg.StoriesGetStoriesArchiveRequest) (bin.Encoder, error) {
		out := &tg.StoriesStories{Count: len(r.who.Stories)}
		for _, s := range slices.Backward(r.who.Stories) {
			if len(out.Stories) < in.Limit {
				out.Stories = append(out.Stories, s.item())
			}
		}
		return out, nil
	})
	on(f, false, func(r *request, in *tg.StoriesGetStoryViewsListRequest) (bin.Encoder, error) {
		i := slices.IndexFunc(r.who.Stories, func(s *Story) bool { return s.ID == in.ID })
		if i < 0 {
			return nil, rpc(400, "STORY_ID_INVALID")
		}
		s := r.who.Stories[i]
		var list []*tg.StoryView
		for _, v := range s.Viewers {
			// The list closes, and only reactions stay visible.
			if v.Reaction != nil || time.Now().Before(s.Expires.Add(ViewersPeriod)) {
				list = append(list, v)
			}
		}
		out := &tg.StoriesStoryViewsList{Count: len(list), ViewsCount: len(s.Viewers), Users: f.users(r.who)}
		begin, _ := strconv.Atoi(in.Offset)
		end := min(begin+in.Limit, len(list))
		for _, v := range list[min(begin, end):end] {
			v := *v
			out.Views = append(out.Views, &v)
		}
		if end < len(list) {
			out.SetNextOffset(strconv.Itoa(end))
		}
		return out, nil
	})
	on(f, false, func(r *request, in *tg.UpdatesGetStateRequest) (bin.Encoder, error) {
		return r.who.state(), nil
	})
	on(f, false, func(r *request, in *tg.UpdatesGetDifferenceRequest) (bin.Encoder, error) {
		r.who.online = true
		messages, other := r.who.Box.since(in.Pts, 0)
		for _, id := range r.who.channels {
			if c := f.Channels[id]; c.Changed.Unix() >= int64(in.Date) {
				u := &tg.UpdateChannelTooLong{ChannelID: id}
				u.SetPts(c.pts)
				other = append(other, u)
			}
		}
		if len(messages)+len(other) == 0 {
			return &tg.UpdatesDifferenceEmpty{Date: int(time.Now().Unix()), Seq: 1}, nil
		}
		return &tg.UpdatesDifference{NewMessages: messages, OtherUpdates: other, Users: f.users(r.who), Chats: f.chats(r.who), State: *r.who.state()}, nil
	})
	on(f, false, func(r *request, in *tg.UpdatesGetChannelDifferenceRequest) (bin.Encoder, error) {
		id := in.Channel.(*tg.InputChannel)
		c := f.Channels[id.ChannelID]
		if c == nil || !slices.Contains(r.who.channels, id.ChannelID) {
			return nil, rpc(400, "CHANNEL_PRIVATE")
		}
		if id.AccessHash != c.info.AccessHash {
			return nil, rpc(400, "CHANNEL_INVALID")
		}
		if c.TooLong {
			c.TooLong = false
			d := &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: c.info.ID}}
			d.SetPts(c.pts)
			var last []tg.MessageClass
			for _, m := range c.Messages {
				last = append(last, m)
			}
			return &tg.UpdatesChannelDifferenceTooLong{Final: true, Dialog: d, Messages: last, Users: f.users(r.who), Chats: f.chats(r.who)}, nil
		}
		messages, other := c.since(in.Pts, c.info.ID)
		if len(messages)+len(other) == 0 {
			return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: c.pts, Timeout: 1}, nil
		}
		return &tg.UpdatesChannelDifference{Final: true, Pts: c.pts, Timeout: 1, NewMessages: messages, OtherUpdates: other, Users: f.users(r.who), Chats: f.chats(r.who)}, nil
	})
	on(f, false, func(r *request, in *tg.MessagesGetDialogsRequest) (bin.Encoder, error) {
		out := &tg.MessagesDialogsSlice{Users: f.users(r.who), Chats: f.chats(r.who)}
		if in.FolderID != 0 {
			return &tg.MessagesDialogs{}, nil
		}
		out.Count = len(r.who.channels)
		// Pages of three.
		begin := 0
		if p, ok := in.OffsetPeer.(*tg.InputPeerChannel); ok {
			begin = slices.Index(r.who.channels, p.ChannelID) + 1
		}
		for _, id := range r.who.channels[begin:min(begin+3, len(r.who.channels))] {
			d := &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: id}, TopMessage: 1}
			d.SetPts(f.Channels[id].pts)
			out.Dialogs = append(out.Dialogs, d)
			out.Messages = append(out.Messages, &tg.Message{ID: 1, PeerID: d.Peer, Date: 1000 - begin})
		}
		return out, nil
	})
	on(f, false, func(r *request, in *tg.MessagesGetMessagesRequest) (bin.Encoder, error) {
		return &tg.MessagesMessages{Messages: r.who.Box.get(in.ID)}, nil
	})
	on(f, false, func(r *request, in *tg.ChannelsGetMessagesRequest) (bin.Encoder, error) {
		c := f.Channels[in.Channel.(*tg.InputChannel).ChannelID]
		return &tg.MessagesChannelMessages{Messages: c.get(in.ID)}, nil
	})
	on(f, false, func(r *request, in *tg.MessagesGetRichMessageRequest) (bin.Encoder, error) {
		m := *r.who.Box.Messages[in.ID]
		m.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextPlain{Text: "all of the long text"}}}})
		return &tg.MessagesMessages{Messages: []tg.MessageClass{&m}}, nil
	})
	on(f, false, func(r *request, in *tg.UploadGetFileRequest) (bin.Encoder, error) {
		var id int64
		var reference []byte
		switch l := in.Location.(type) {
		case *tg.InputPhotoFileLocation:
			id, reference = l.ID, l.FileReference
		case *tg.InputDocumentFileLocation:
			id, reference = l.ID, l.FileReference
		}
		file := f.Files[id]
		if file == nil {
			return nil, rpc(400, "FILE_ID_INVALID")
		}
		if file.dc != r.DC {
			return nil, rpc(303, fmt.Sprint("FILE_MIGRATE_", file.dc))
		}
		if !bytes.Equal(reference, file.Reference) {
			return nil, rpc(400, "FILE_REFERENCE_EXPIRED")
		}
		if file.UrgentCut > 0 && in.Offset >= int64(file.UrgentCut) {
			file.UrgentCut = 0
			return nil, rpc(500, "STORAGE_BROKEN")
		}
		begin := min(int(in.Offset), len(file.content))
		return &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: file.content[begin:min(begin+in.Limit, len(file.content))]}, nil
	})
}

func (p *Person) user(self bool) *tg.User {
	u := &tg.User{ID: p.id, FirstName: p.Name, Self: self}
	u.SetAccessHash(p.id * 7)
	u.SetFlags()
	return u
}

func (p *Person) state() *tg.UpdatesState {
	return &tg.UpdatesState{Pts: p.Box.pts, Date: int(time.Now().Unix()), Seq: 1}
}

// Add adds a person who can log in.
func (f *Telegram) Add(phone string, id int64) *Person {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	p := &Person{id: id, Name: fmt.Sprint("Person ", id), Home: 2, Code: "12345", Box: newBox()}
	f.People[phone] = p
	return p
}

func newBox() Box { return Box{pts: 100, Messages: map[int]*tg.Message{}} }

func (f *Telegram) AddChannel(id int64, change func(c *tg.Channel), members ...*Person) *Channel {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	c := &Channel{Box: newBox(), info: &tg.Channel{ID: id, Title: fmt.Sprint("Channel ", id), Photo: &tg.ChatPhotoEmpty{}, Megagroup: true}}
	c.info.SetAccessHash(id * 3)
	if change != nil {
		change(c.info)
	}
	c.info.SetFlags()
	f.Channels[id] = c
	for _, p := range members {
		p.channels = append(p.channels, id)
	}
	return c
}

// Answers are encoded later and at the same time, which also sets the flags. So
// each one gets its own copy.
func (f *Telegram) users(p *Person) []tg.UserClass {
	list := []tg.UserClass{p.user(true)}
	for _, u := range f.Contacts {
		u := *u
		list = append(list, &u)
	}
	return list
}

func (f *Telegram) chats(p *Person) (list []tg.ChatClass) {
	for _, c := range f.Groups {
		c := *c
		c.Photo = &tg.ChatPhotoEmpty{}
		list = append(list, &c)
	}
	for _, id := range p.channels {
		c := *f.Channels[id].info
		list = append(list, &c)
	}
	return list
}

func (b *Box) get(ids []tg.InputMessageClass) (list []tg.MessageClass) {
	for _, id := range ids {
		n := id.(*tg.InputMessageID).ID
		if m := b.Messages[n]; m != nil {
			list = append(list, m)
		} else {
			list = append(list, &tg.MessageEmpty{ID: n})
		}
	}
	return list
}

// since answers like Telegram: only the present state of each message.
func (b *Box) since(pts int, channel int64) (messages []tg.MessageClass, other []tg.UpdateClass) {
	done := map[int]bool{}
	for _, c := range b.log {
		if c.pts <= pts {
			continue
		}
		m := b.Messages[c.id]
		switch {
		case c.kind == 'd' || c.kind == 'r':
			other = append(other, b.update(c, channel))
		case m == nil || done[c.id]:
		case c.kind == 'n':
			messages = append(messages, m)
			done[c.id] = true
		case c.kind == 'e':
			other = append(other, b.update(c, channel))
			done[c.id] = true
		}
	}
	return messages, other
}

func (b *Box) update(c Change, channel int64) tg.UpdateClass {
	m := b.Messages[c.id]
	switch {
	case c.kind == 'n' && channel != 0:
		return &tg.UpdateNewChannelMessage{Message: m, Pts: c.pts, PtsCount: 1}
	case c.kind == 'n':
		return &tg.UpdateNewMessage{Message: m, Pts: c.pts, PtsCount: 1}
	case c.kind == 'e' && channel != 0:
		return &tg.UpdateEditChannelMessage{Message: m, Pts: c.pts, PtsCount: 1}
	case c.kind == 'e':
		return &tg.UpdateEditMessage{Message: m, Pts: c.pts, PtsCount: 1}
	case c.kind == 'r':
		u := &tg.UpdateReadMessagesContents{Messages: []int{c.id}, Pts: c.pts, PtsCount: 1}
		u.SetDate(c.date)
		return u
	case channel != 0:
		return &tg.UpdateDeleteChannelMessages{ChannelID: channel, Messages: []int{c.id}, Pts: c.pts, PtsCount: 1}
	}
	return &tg.UpdateDeleteMessages{Messages: []int{c.id}, Pts: c.pts, PtsCount: 1}
}

func (b *Box) apply(kind byte, id int, m *tg.Message) Change {
	b.pts++
	c := Change{b.pts, kind, id, int(time.Now().Unix())}
	b.log = append(b.log, c)
	if m != nil {
		m.SetFlags()
		b.Messages[id] = m
	}
	return c
}

// Happen changes the account's private chats and groups, and pushes the update
// if the account is online.
func (f *Telegram) Happen(p *Person, kind byte, id int, m *tg.Message) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	c := p.Box.apply(kind, id, m)
	u := p.Box.update(c, 0)
	if kind == 'd' {
		delete(p.Box.Messages, id)
	}
	f.Push(p, u)
}

func (f *Telegram) HappenIn(channel int64, kind byte, id int, m *tg.Message) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	b := f.Channels[channel]
	b.Changed = time.Now()
	c := b.apply(kind, id, m)
	u := b.update(c, channel)
	if kind == 'd' {
		delete(b.Messages, id)
	}
	for _, p := range f.People {
		if slices.Contains(p.channels, channel) {
			f.Push(p, u)
		}
	}
}

// Together collects what happens in fn and pushes it in packs, as Telegram does
// it when a lot happens at once.
func (f *Telegram) Together(fn func()) {
	f.Mu.Lock()
	f.packs = map[*Person][]tg.UpdateClass{}
	f.Mu.Unlock()
	fn()
	f.Mu.Lock()
	defer f.Mu.Unlock()
	packs := f.packs
	f.packs = nil
	for p, all := range packs {
		for pack := range slices.Chunk(all, 100) {
			f.Push(p, pack...)
		}
	}
}

func (f *Telegram) Push(p *Person, updates ...tg.UpdateClass) {
	if p.Quiet {
		p.Missed = append(p.Missed, updates...)
		return
	}
	if p.Server == nil {
		return
	}
	if f.packs != nil {
		f.packs[p] = append(f.packs[p], updates...)
		return
	}
	// An error means that the connection is gone. The difference will tell.
	p.Server.Send(context.Background(), p.Session, tgtest.MessageFromServer, &tg.Updates{
		Updates: updates, Users: f.users(p), Chats: f.chats(p), Date: int(time.Now().Unix()),
	})
}

// Revoke ends all logins of a person, as another device does it.
func (f *Telegram) Revoke(p *Person) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for key, who := range f.Logins {
		if who == p {
			delete(f.Logins, key)
		}
	}
	p.online = false
	if p.Server != nil {
		p.Server.ForceDisconnect(p.Session)
	}
}

func (f *Telegram) SetFile(id int64, content []byte, dc int) *File {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	file := &File{content: content, dc: dc, Reference: []byte("ref1")}
	f.Files[id] = file
	return file
}

func (f *Telegram) Document(id int64, content []byte, dc int) *tg.MessageMediaDocument {
	file := f.SetFile(id, content, dc)
	m := &tg.MessageMediaDocument{}
	m.SetDocument(&tg.Document{ID: id, AccessHash: 1, FileReference: file.Reference, MimeType: "text/plain", Size: int64(len(content)), DCID: dc,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: fmt.Sprint(id, ".txt")}}})
	m.SetFlags()
	return m
}

// Photo returns a photo that disappears ttl seconds after it was seen, or stays
// if ttl is 0.
func (f *Telegram) Photo(id int64, content []byte, dc, ttl int) *tg.MessageMediaPhoto {
	file := f.SetFile(id, content, dc)
	m := &tg.MessageMediaPhoto{}
	m.SetPhoto(&tg.Photo{ID: id, AccessHash: 1, FileReference: file.Reference, DCID: dc, Sizes: []tg.PhotoSizeClass{
		&tg.PhotoSize{Type: "m", W: 100, H: 100, Size: 10}, &tg.PhotoSize{Type: "y", W: 800, H: 600, Size: len(content)},
	}})
	if ttl != 0 {
		m.SetTTLSeconds(ttl)
	}
	m.SetFlags()
	return m
}

// The server side of https://core.telegram.org/api/srp.

var (
	srpPrime, _ = new(big.Int).SetString("C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C3720FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F642477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B", 16)
	srpG        = big.NewInt(3)
)

func pad(n *big.Int) []byte { return n.FillBytes(make([]byte, 256)) }

func sha(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func (f *Telegram) SetPassword(p *Person, password, hint string) {
	p.password, p.hint = password, hint
	p.algo = &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{Salt1: []byte("salt-one"), Salt2: []byte("salt-two"), G: 3, P: pad(srpPrime)}
	v, err := auth.NewPasswordHash([]byte(password), p.algo)
	if err != nil {
		panic(err)
	}
	p.verifier = new(big.Int).SetBytes(v)
	secret := make([]byte, 256)
	rand.Read(secret)
	p.srpB = new(big.Int).SetBytes(secret)
}

func (p *Person) publicB() *big.Int {
	k := new(big.Int).SetBytes(sha(pad(srpPrime), pad(srpG)))
	b := new(big.Int).Exp(srpG, p.srpB, srpPrime)
	b.Add(b, k.Mul(k, p.verifier))
	return b.Mod(b, srpPrime)
}

func (p *Person) passwordParameters() *tg.AccountPassword {
	out := &tg.AccountPassword{HasPassword: true, NewAlgo: p.algo, NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{}, SecureRandom: make([]byte, 256)}
	out.SetCurrentAlgo(p.algo)
	out.SetSRPB(pad(p.publicB()))
	out.SetSRPID(9)
	if p.hint != "" {
		out.SetHint(p.hint)
	}
	return out
}

func (p *Person) check(in *tg.InputCheckPasswordSRP) bool {
	a := new(big.Int).SetBytes(in.A)
	b := p.publicB()
	u := new(big.Int).SetBytes(sha(pad(a), pad(b)))
	s := new(big.Int).Exp(p.verifier, u, srpPrime)
	s.Mul(s, a).Exp(s, p.srpB, srpPrime)
	hp, hg := sha(pad(srpPrime)), sha(pad(srpG))
	for i := range hp {
		hp[i] ^= hg[i]
	}
	return bytes.Equal(in.M1, sha(hp, sha(p.algo.Salt1), sha(p.algo.Salt2), pad(a), pad(b), sha(pad(s))))
}

const (
	Alice   = int64(555)
	Bot     = int64(666)
	APIHash = "0123456789abcdef5ec7e7a91ba54000"
)
