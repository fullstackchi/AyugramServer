package recorder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/log"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"ayugram-server/store"
)

// recording is every call that the server makes with a stored login. None of
// them changes anything at Telegram or is visible to anyone. In particular,
// account.updateStatus and all calls that mark something as read, viewed or
// played are missing.
var recording = []string{
	"users.getUsers", // only gotd's check of the own login
	"updates.getState",
	"updates.getDifference",
	"updates.getChannelDifference",
	"messages.getDialogs",
	"messages.getMessages",
	"channels.getMessages",
	"messages.getRichMessage",
	"upload.getFile",
	"auth.exportAuthorization", // files on other data centres
	"help.getAppConfig",        // tells whether the account is frozen
	"stories.getPeerStories",   // only the account's own stories, here and below
	"stories.getStoriesArchive",
	"stories.getStoryViewsList",
}

// signingIn is every call that a login makes.
var signingIn = []string{
	"users.getUsers",
	"auth.sendCode",
	"auth.resendCode",
	"auth.signIn",
	"auth.checkPassword",
	"account.getPassword",
	"account.sendVerifyEmailCode",
	"account.verifyEmail",
	"auth.resetLoginEmail",
	"auth.logOut",
}

// only refuses every call that is not in the list, before it is sent. It must
// be the first middleware.
func only(list []string) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			if name := telegram.MethodName(input); !slices.Contains(list, name) {
				return fmt.Errorf("the call %s is not allowed", name)
			}
			return next.Invoke(ctx, input, output)
		}
	})
}

const (
	// callTimeout is for one attempt. Without it, a lost answer could block an
	// account forever.
	callTimeout = 2 * time.Minute
	// channelTimeout is shorter, because gotd stops everything else when more
	// than ten updates of a channel arrive while it waits for this answer.
	channelTimeout = 15 * time.Second
	// channelRetry is the pause after a request about a channel failed.
	channelRetry = time.Minute
	// privateRetry is the same for the private chats. It doubles with each
	// failure. gotd would ask again for each message that arrives.
	privateRetry    = 5 * time.Second
	maxPrivateRetry = time.Minute
	tooManyWait     = time.Minute
	// After a new connection, all news are asked for. The pause is for updates
	// that Telegram repeats by itself: only they have the content of a message
	// that was deleted meanwhile, and gotd ignores them once it has the news.
	reconnectPause    = 3 * time.Second
	reconnectInterval = time.Minute // at most one request in this time
)

// Names for the setup of connections in the table of demanded waits.
const (
	connSetup = "connection"
	fileSetup = "connection for files"
)

// setupLog takes the place of gotd's logger, only to notice that Telegram
// refused to set up a connection. gotd would try again every few seconds, for
// ever, and no middleware sees these requests.
type setupLog struct {
	refused func(primary bool, wait time.Duration)
}

func (l setupLog) Enabled(_ context.Context, level log.Level) bool { return level == log.LevelDebug }

func (l setupLog) Log(_ context.Context, _ log.Level, text string, attrs ...log.Attr) {
	if text != "Retrying connection initialization" { // TestSetupFlood fails if a new gotd changes it
		return
	}
	primary, wait := false, time.Duration(0)
	for _, a := range attrs {
		if d, ok := tgerr.AsFloodWait(a.Value.Error()); ok {
			wait = d
		}
		if a.Key == "conn_id" && a.Value.Kind() == log.KindInt64 && a.Value.Int64() == 0 {
			primary = true
		}
	}
	if wait > 0 { // a wait of 0 is common, and gotd handles it
		l.refused(primary, wait)
	}
}

// tooMany notices error 429 of the transport: there were too many connections,
// or too much on one. Telegram names no time, and gotd would try again every few
// seconds. After the first wait, account.run makes longer and longer pauses.
func tooMany(refused func(primary bool, wait time.Duration)) func(telegram.ConnDeadEvent) {
	return func(e telegram.ConnDeadEvent) {
		var transport *codec.ProtocolErr
		if errors.As(e.Err, &transport) && transport.Code == codec.CodeTransportFlood {
			refused(e.Kind == telegram.ConnKindPrimary, tooManyWait)
		}
	}
}

// pacer knows when the next call of each method may go out. An account has only
// one, over all its connections. What Telegram demands is also stored, so that
// it survives a restart of the program.
type pacer struct {
	store   *store.Store
	account int64
	log     *slog.Logger

	mu      sync.Mutex
	next    map[string]time.Time // our own pace
	blocked map[string]time.Time // demanded by Telegram
}

func (s *Service) pacer(ctx context.Context, account int64) (*pacer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pacers[account]; p != nil {
		return p, nil
	}
	blocked, err := s.Store.Waits(ctx, account)
	if err != nil {
		return nil, err
	}
	p := &pacer{store: s.Store, account: account, log: s.Log.With("account", account), next: map[string]time.Time{}, blocked: blocked}
	if s.pacers == nil {
		s.pacers = map[int64]*pacer{}
	}
	s.pacers[account] = p
	return p, nil
}

// demand notes that Telegram wants to be left alone.
func (p *pacer) demand(ctx context.Context, method string, wait time.Duration) {
	p.log.Warn("Telegram asked to wait", "method", method, "time", wait)
	until := time.Now().Add(wait + time.Second)
	p.mu.Lock()
	if until.Before(p.blocked[method]) {
		until = p.blocked[method]
	}
	p.blocked[method] = until
	p.mu.Unlock()
	err := p.store.Update(context.WithoutCancel(ctx), func(t *store.Tx) error { return t.PutWait(p.account, method, until) })
	if err != nil {
		p.log.Error("storing a waiting time failed", "error", err)
	}
}

// refused returns an error while Telegram forbids a call.
func (p *pacer) refused(method string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := time.Until(p.blocked[method]); d > 0 {
		return floodWait(d)
	}
	return nil
}

func floodWait(d time.Duration) error {
	return tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", int((d+time.Second-1)/time.Second)))
}

// book returns when a call may go out, and moves the turn of the next one.
func (p *pacer) book(method string, interval time.Duration) time.Time {
	at := time.Now()
	for _, t := range []time.Time{p.next[method], p.blocked[method]} {
		if t.After(at) {
			at = t
		}
	}
	p.next[method] = at.Add(interval)
	return at
}

// wait returns when it is this call's turn. A waiting time that Telegram
// demands meanwhile also holds up the calls that are already in line.
func (p *pacer) wait(ctx context.Context, method string, interval time.Duration) error {
	p.mu.Lock()
	at := p.book(method, interval)
	p.mu.Unlock()
	for {
		if err := sleep(ctx, time.Until(at)); err != nil {
			return err
		}
		p.mu.Lock()
		if !at.Before(p.blocked[method]) {
			p.mu.Unlock()
			return ctx.Err()
		}
		at = p.book(method, interval)
		p.mu.Unlock()
	}
}

// calls sends the calls of one connection at a slow, even pace, and never
// earlier than Telegram demands.
//
// Requests for differences do not wait here: gotd would handle nothing else
// meanwhile, and a private message that is deleted soon would be lost. They are
// refused with a waiting time instead. gotd understands it and goes on.
type calls struct {
	*pacer
	interval func(method string) time.Duration
	quiet    time.Duration // a quiet channel is asked about again after this time
	// ask makes gotd request a difference, of the private chats if channel is 0.
	ask func(ctx context.Context, channel int64)

	// Protected by mu.
	turns    map[int64]time.Time // the channels in line, 0 for the private chats
	followed map[int64]bool      // the channels that gotd follows
	arriving map[int64]bool      // the last difference has come, but it is not stored yet
	settled  map[int64]bool      // all news are stored, as far as is known, 0 for the private chats
	pause    time.Duration       // after the last request for private news, 0 if it did not fail
	fetched  time.Time           // when the last successful request for private news began
	again    *time.Timer         // asks for the news after a new connection
	asked    time.Time           // when it last did

	reported chan struct{} // Telegram has reported changed channels

	// The signs of life of gotd's main loop, for the watchdog.
	signs atomic.Int64 // how many
	alive atomic.Int64 // the time of the last one in Unix seconds
}

func newCalls(p *pacer, interval func(method string) time.Duration, quiet time.Duration) *calls {
	return &calls{
		pacer: p, interval: interval, quiet: quiet, turns: map[int64]time.Time{}, followed: map[int64]bool{},
		arriving: map[int64]bool{}, settled: map[int64]bool{}, reported: make(chan struct{}, 1),
	}
}

// sign is called when gotd's main loop has done something.
func (c *calls) sign() {
	c.alive.Store(time.Now().Unix())
	c.signs.Add(1)
}

// arrived notes the last difference of a channel. gotd stores its content and
// then the new position, which calls stored.
func (c *calls) arrived(channel int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.arriving[channel] = true
}

// stored is called after gotd has stored a new position.
func (c *calls) stored(channel int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.arriving[channel] {
		delete(c.arriving, channel)
		c.settled[channel] = true
	}
}

// settle is for a channel about which nothing more will come.
func (c *calls) settle(channel int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settled[channel] = true
}

// unsettled is called when news of a channel may be missing.
func (c *calls) unsettled(channel int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.arriving, channel)
	delete(c.settled, channel)
}

// unsettle is called when the connection breaks: news may be missed.
func (c *calls) unsettle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.arriving)
	clear(c.settled)
}

func (c *calls) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		method := telegram.MethodName(input)
		switch in := input.(type) {
		case *tg.UpdatesGetDifferenceRequest:
			err := c.difference(ctx, method, 0, func() error { return c.send(ctx, next, input, output, callTimeout) })
			if _, answered := tgerr.As(err); err == nil || answered { // also while Telegram demands to wait
				c.sign()
			}
			if err == nil {
				err = c.report(ctx, output)
			}
			if box, ok := output.(*tg.UpdatesDifferenceBox); ok && err == nil {
				switch box.Difference.(type) {
				case *tg.UpdatesDifference, *tg.UpdatesDifferenceEmpty:
					c.arrived(0)
				}
			}
			return err
		case *tg.UpdatesGetChannelDifferenceRequest:
			id := in.Channel.(*tg.InputChannel).ChannelID
			err := c.difference(ctx, method, id, func() error { return c.send(ctx, next, input, output, channelTimeout) })
			if err == nil {
				c.rest(output)
				c.last(id, output)
			}
			return err
		}
		for {
			if err := c.wait(ctx, method, c.interval(method)); err != nil {
				return err
			}
			err := c.send(ctx, next, input, output, callTimeout)
			wait, flood := tgerr.AsFloodWait(err)
			if !flood {
				return err
			}
			c.demand(ctx, method, wait)
		}
	}
}

func (c *calls) send(ctx context.Context, next tg.Invoker, input bin.Encoder, output bin.Decoder, timeout time.Duration) error {
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := next.Invoke(call, input, output)
	if _, flood := tgerr.AsFloodWait(err); err != nil && !flood && ctx.Err() == nil {
		c.log.Warn("a call to Telegram failed", "method", telegram.MethodName(input), "error", err)
	}
	return err
}

// difference sends a request if it is its turn. Otherwise it gets a turn, and
// the answer says when to come back.
func (c *calls) difference(ctx context.Context, method string, channel int64, send func() error) error {
	// Something may be missing. A timer that Telegram has changed must not run
	// out before that is known.
	c.unsettled(channel)
	if d := c.turn(ctx, method, channel); d > 0 {
		return floodWait(d)
	}
	begin := time.Now()
	err := send()
	if wait, flood := tgerr.AsFloodWait(err); flood {
		c.demand(ctx, method, wait)
		return floodWait(c.turn(ctx, method, channel))
	}
	if ctx.Err() != nil {
		return err
	}
	if channel == 0 {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil {
			c.fetched, c.pause = begin, 0
			return nil
		}
		c.pause = min(max(2*c.pause, privateRetry), maxPrivateRetry)
		c.queue(ctx, 0, time.Now().Add(c.pause))
		return err
	}
	if err != nil && !refused(err) {
		c.mu.Lock()
		c.queue(ctx, channel, time.Now().Add(channelRetry))
		c.mu.Unlock()
		return err
	}
	if err != nil {
		c.settle(channel)
	}
	if err := c.store.Update(ctx, func(t *store.Tx) error { return t.SetAsked(c.account, channel, time.Now().Unix()) }); err != nil && ctx.Err() == nil {
		c.log.Error("storing failed", "error", err)
	}
	return err
}

// reconnected makes gotd ask for the news once after a new connection. Telegram
// may continue the old session, and then nothing says that something was missed.
// The changed channels are part of the answer.
func (c *calls) reconnected(ctx context.Context, connected func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.again != nil {
		c.again.Stop()
	}
	begin := time.Now()
	c.again = time.AfterFunc(max(reconnectPause, time.Until(c.asked.Add(reconnectInterval))), func() {
		c.mu.Lock()
		// Without a connection, the next one comes here again.
		needed := ctx.Err() == nil && connected() && c.fetched.Before(begin)
		if needed {
			c.asked = time.Now()
		}
		c.mu.Unlock()
		if needed {
			c.ask(ctx, 0)
		}
	})
}

// turn returns 0 if the request may go out now.
func (c *calls) turn(ctx context.Context, method string, channel int64) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.followed[channel] = true
	at, inLine := c.turns[channel]
	if !inLine || at.Before(c.blocked[method]) {
		at = c.book(method, c.interval(method))
		c.queue(ctx, channel, at)
	}
	if d := time.Until(at); d > 0 {
		return d
	}
	delete(c.turns, channel)
	return 0
}

// queue gives a channel a turn. gotd forgets some of its requests that were
// refused, so the turn that nobody uses is a reason to ask it again.
func (c *calls) queue(ctx context.Context, channel int64, at time.Time) {
	c.turns[channel] = at
	if d := time.Until(at); d > 0 {
		time.AfterFunc(d+2*time.Second, func() {
			c.mu.Lock()
			unused := c.turns[channel].Equal(at)
			c.mu.Unlock()
			if unused && ctx.Err() == nil {
				c.ask(ctx, channel)
			}
		})
	}
}

// report notes the channels that Telegram reports as changed, so that they are
// not forgotten if the program stops before it was their turn. The ones that
// gotd does not follow yet are left to account.follow, because gotd would ask
// about them twice: when it starts to follow, and for the report.
func (c *calls) report(ctx context.Context, output bin.Decoder) error {
	box, ok := output.(*tg.UpdatesDifferenceBox)
	if !ok {
		return nil
	}
	var list *[]tg.UpdateClass
	switch d := box.Difference.(type) {
	case *tg.UpdatesDifference:
		list = &d.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		list = &d.OtherUpdates
	default:
		return nil
	}
	var ops []func(*store.Tx) error
	c.mu.Lock()
	*list = slices.DeleteFunc(*list, func(u tg.UpdateClass) bool {
		long, ok := u.(*tg.UpdateChannelTooLong)
		if !ok {
			return false
		}
		ops = append(ops, func(t *store.Tx) error { return t.SetAsked(c.account, long.ChannelID, 0) })
		return !c.followed[long.ChannelID]
	})
	c.mu.Unlock()
	if len(ops) == 0 {
		return nil
	}
	if err := c.store.Batch(ctx, ops); err != nil {
		return err // gotd asks again
	}
	select {
	case c.reported <- struct{}{}:
	default:
	}
	return nil
}

// rest changes the time after which gotd asks about a quiet channel again.
// Telegram's own suggestion is meant for a chat that is open on the screen.
// Live updates arrive without asking.
func (c *calls) rest(output bin.Decoder) {
	box, ok := output.(*tg.UpdatesChannelDifferenceBox)
	if !ok {
		return
	}
	// Not all at the same time.
	seconds := int((c.quiet + rand.N(c.quiet/6)) / time.Second)
	switch d := box.ChannelDifference.(type) {
	case *tg.UpdatesChannelDifference:
		d.SetTimeout(seconds)
	case *tg.UpdatesChannelDifferenceEmpty:
		d.SetTimeout(seconds)
	case *tg.UpdatesChannelDifferenceTooLong:
		d.SetTimeout(seconds)
	}
}

// last notes a difference after which no other one follows.
func (c *calls) last(channel int64, output bin.Decoder) {
	box, ok := output.(*tg.UpdatesChannelDifferenceBox)
	if !ok {
		return
	}
	// After a difference that is too long, handler.gap stores the messages.
	switch d := box.ChannelDifference.(type) {
	case *tg.UpdatesChannelDifferenceEmpty:
		c.arrived(channel)
	case *tg.UpdatesChannelDifference:
		if d.Final {
			c.arrived(channel)
		}
	}
}

// refused tells whether Telegram said no, and would say it again. Other errors
// are faults of the network or of Telegram.
func refused(err error) bool {
	e, answered := tgerr.As(err)
	return answered && e.Code > 0 && e.Code < 500
}

// pace is slower in the first hour after a login, when Telegram watches a new
// session most closely.
func pace(method string, created time.Time) time.Duration {
	switch method {
	case "updates.getDifference": // private messages never wait for our own pace
		return 0
	case "upload.getFile": // limited by the small number of downloads
		return 0
	case "messages.getDialogs", "stories.getPeerStories", "stories.getStoriesArchive", "stories.getStoryViewsList":
		return 2 * time.Second
	case "updates.getChannelDifference":
		if time.Since(created) < time.Hour {
			return 3 * time.Second
		}
		return time.Second
	}
	return 300 * time.Millisecond
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
