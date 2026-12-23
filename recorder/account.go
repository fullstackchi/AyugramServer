package recorder

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"ayugram-server/store"
	"ayugram-server/wire"
)

const maxRestart = 10 * time.Minute

// account follows one login.
type account struct {
	*Service
	session store.Session
	id      int64
	log     *slog.Logger
	wake    chan struct{} // there may be something to download
	recheck chan struct{} // the account may have been frozen

	frozen    atomic.Pointer[string] // the note for a frozen account
	checked   atomic.Bool            // Telegram accepted the login in this connection
	connected atomic.Int64           // since when, in Unix seconds; 0 if not connected
	attempts  atomic.Int64           // changes whenever gotd begins to connect, succeeds or fails

	viewersPeriod atomic.Int64 // how long the viewers of a story are named after its end, 0 if unknown
}

func newAccount(s *Service, v store.Session) *account {
	return &account{Service: s, session: v, id: v.Account, log: s.Log.With("account", v.Account), wake: make(chan struct{}, 1), recheck: make(chan struct{}, 1)}
}

// run returns when ctx ends or the login has ended.
func (a *account) run(ctx context.Context) {
	delay := a.timing.restart
	for a.session.Logout {
		err := a.LogOut(ctx, a.session)
		if err == nil || ctx.Err() != nil {
			return
		}
		wait := atLeast(delay, err)
		a.log.Error("the login could not be ended yet", "error", err, "next try in", wait)
		if sleep(ctx, wait) != nil {
			return
		}
		delay = min(delay*2, maxRestart)
	}
	for {
		begin := time.Now()
		err := a.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if isLost(err) {
			a.log.Error("Telegram ended this login. The data stays. Log in again to continue.", "error", err)
			for a.Store.Update(ctx, func(t *store.Tx) error { return t.EndSession(a.session.ID, whyLost(err)) }) != nil {
				if sleep(ctx, a.timing.restart) != nil {
					return
				}
			}
			return
		}
		if time.Since(begin) > maxRestart {
			delay = a.timing.restart
		}
		wait := atLeast(delay, err)
		a.log.Error("the connection to Telegram stopped", "error", err, "next try in", wait)
		if sleep(ctx, wait) != nil {
			return
		}
		delay = min(delay*2, maxRestart)
	}
}

// atLeast makes a pause as long as Telegram demands.
func atLeast(pause time.Duration, err error) time.Duration {
	d, _ := tgerr.AsFloodWait(err)
	return max(pause, d)
}

func isLost(err error) bool {
	var lost *telegram.AuthLostError
	return errors.As(err, &lost) || telegram.IsAuthLost(err)
}

// whyLost explains the end of a login to the owner.
func whyLost(err error) string {
	for code, text := range map[string]string{
		"SESSION_REVOKED":      "The login was ended on another device.",
		"USER_DEACTIVATED":     "Telegram says that this account was deleted.",
		"USER_DEACTIVATED_BAN": "Telegram has banned this account.",
		"AUTH_KEY_DUPLICATED":  "The login was used in two places at the same time. Never run a copy of the data folder.",
	} {
		if tgerr.Is(err, code) {
			return text
		}
	}
	return "Telegram ended the login. This happens when it is removed from the list of devices."
}

// LogOut ends a login at Telegram and then here. The messages stay. Nobody else
// may be using the login. While Telegram demands to wait, the error is a flood
// wait, and nothing is sent.
func (s *Service) LogOut(ctx context.Context, v store.Session) error {
	const method = "auth.logOut"
	pacer, err := s.pacer(ctx, v.Account)
	if err != nil {
		return err
	}
	if err := errors.Join(pacer.refused(method), pacer.refused(connSetup)); err != nil {
		return err
	}
	connection, disconnect := context.WithTimeout(ctx, 2*time.Minute)
	defer disconnect()
	// A copy, so that a failure leaves the stored login for the next try.
	data := &session.StorageMemory{}
	if err := data.StoreSession(ctx, v.Data); err != nil {
		return err
	}
	options := s.Telegram
	options.SessionStorage = data
	options.NoUpdates = true
	options.Device = device(s.Version)
	options.Middlewares = []telegram.Middleware{only([]string{method}), &loginCalls{}}
	refused := func(_ bool, wait time.Duration) {
		pacer.demand(ctx, connSetup, wait)
		disconnect()
	}
	options.Logger = setupLog{refused}
	options.ReconnectionBackoff = newReconnection
	options.OnConnDead = tooMany(refused)
	client := telegram.NewClient(v.APIID, v.APIHash, options)
	ended := false
	err = client.Run(connection, func(ctx context.Context) error {
		_, err := client.LogOut(ctx)
		ended = err == nil
		return err
	})
	if d, ok := tgerr.AsFloodWait(err); ok {
		pacer.demand(ctx, method, d)
	}
	if !ended {
		return errors.Join(pacer.refused(connSetup), err, connection.Err())
	}
	return s.Store.Update(context.WithoutCancel(ctx), func(t *store.Tx) error { return t.EndSession(v.ID, "You logged out.") })
}

// device is honest about what is connected. The user sees it in Telegram's list
// of devices.
func device(version string) telegram.DeviceConfig {
	return telegram.DeviceConfig{
		DeviceModel: "ayugram-server", SystemVersion: runtime.GOOS, AppVersion: version,
		SystemLangCode: "en", LangCode: "en",
	}
}

func (a *account) connect(ctx context.Context) error {
	// gotd counts down to the end of its own work, so ours must end first.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.checked.Store(false)
	a.connected.Store(0)
	pacer, err := a.pacer(ctx, a.id)
	if err != nil {
		return err
	}
	if err := pacer.refused(connSetup); err != nil {
		return err
	}
	c := newCalls(pacer, func(method string) time.Duration { return a.timing.pace(method, a.session.Created) }, a.timing.quiet)

	options := a.Telegram
	options.SessionStorage = sessionStorage{a.Store, a.session.ID, func(err error) {
		// gotd would connect again several times per second, for ever.
		if ctx.Err() == nil {
			a.log.Error("storing the login failed", "error", err)
			cancel()
		}
	}}
	options.Device = device(a.Version)
	options.Middlewares = []telegram.Middleware{only(recording), c}
	refused := func(primary bool, wait time.Duration) {
		// gotd cannot end a single connection for files, and it would try again
		// within seconds. So everything ends. After a refused connection for
		// files the account comes back at once, and only the downloads wait.
		method := connSetup
		if !primary {
			method = fileSetup
		}
		pacer.demand(ctx, method, wait)
		cancel()
	}
	options.Logger = setupLog{refused}
	options.ReconnectionBackoff = newReconnection
	options.OnConnDead = tooMany(refused)
	options.OnSelfError = func(_ context.Context, err error) error {
		if isLost(err) {
			return err
		}
		return nil // a network problem, gotd connects again
	}
	options.OnAuthLost = func(_ context.Context, err error) error { return err }
	options.OnSelfSuccess = func(self *tg.User) {
		a.checked.Store(true)
		a.connected.Store(time.Now().Unix())
		err := a.Store.Update(ctx, func(t *store.Tx) error {
			state, note := a.working()
			return errors.Join(t.PutAccount(a.id, userName(self), state), t.SetState(a.id, state, note))
		})
		if err != nil && ctx.Err() == nil {
			a.log.Error("storing the account failed", "error", err)
		}
	}
	options.OnFrozen = func(_ context.Context, f telegram.FreezeState) { a.freeze(f) }
	options.OnConnectionState = func(s telegram.ConnectionState) {
		a.attempts.Add(1)
		if s == telegram.ConnectionStateReady && a.checked.Load() {
			a.connected.Store(time.Now().Unix())
			c.reconnected(ctx, func() bool { return a.connected.Load() != 0 })
		} else if s != telegram.ConnectionStateReady {
			a.connected.Store(0)
			c.unsettle()
		}
	}

	alive, err := a.lastAlive(ctx)
	if err != nil {
		return err
	}
	h := newHandler(a, nil, c)
	manager := a.manager(ctx, h, c)
	options.UpdateHandler = h.before(manager)
	client := telegram.NewClient(a.session.APIID, a.session.APIHash, options)
	h.api = client.API()

	ended := make(chan struct{})
	defer close(ended)
	var work sync.WaitGroup
	defer work.Wait()
	defer cancel()
	work.Go(func() { a.timers(ctx, c) })
	work.Go(func() { h.storeAhead(ctx) })
	go a.watch(ctx, cancel, c, ended)
	err = client.Run(ctx, func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		var loading sync.WaitGroup
		defer loading.Wait()
		defer cancel()
		if err := a.register(ctx, h.api); err != nil {
			return err
		}
		loading.Go(func() { a.watchFreeze(ctx, client) })
		d := &downloads{account: a, client: client, api: h.api, calls: c}
		for _, maxSize := range []int64{quickFile, quickFile, a.Limits.File} {
			loading.Go(func() { d.run(ctx, maxSize) })
		}
		loading.Go(func() { h.lengthen(ctx) })
		loading.Go(func() { a.watchStories(ctx, h.api, alive) })
		loading.Go(func() { a.watchViewers(ctx, h.api) })
		loading.Go(func() { a.follow(ctx, manager, c) })
		c.sign() // from now on, there is a main loop
		return manager.Run(ctx, h.api, a.id, updates.AuthOptions{})
	})
	if refused := pacer.refused(connSetup); refused != nil {
		return refused
	}
	return err
}

func (a *account) manager(ctx context.Context, h *handler, c *calls) *updates.Manager {
	manager := updates.New(updates.Config{
		Handler:          h,
		StopOnApplyError: true,
		Storage:          positions{a.Store, c},
		AccessHasher:     positions{a.Store, c},
		OnChannelGap:     func(g updates.ChannelGap) { h.gap(ctx, g) },
		OnTooLong:        func() { a.log.Warn("too much happened while the server was away, some changes are lost") },
		OnChannelInaccessible: func(id int64) {
			a.log.Info("a channel is no longer accessible, its messages stay", "channel", id)
		},
	})
	c.ask = func(ctx context.Context, channel int64) {
		if channel == 0 {
			manager.Handle(ctx, &tg.UpdatesTooLong{})
			return
		}
		manager.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateChannelTooLong{ChannelID: channel}}})
	}
	return manager
}

// follow tells gotd which channels to follow. gotd asks about a channel at that
// moment. The ones that Telegram has reported as changed come first. The quiet
// ones are spread over a long time: they are only asked about to find what
// Telegram did not report. When a live update arrives, gotd starts to follow
// its channel by itself.
func (a *account) follow(ctx context.Context, manager *updates.Manager, c *calls) {
	last := time.Now()
	for ctx.Err() == nil {
		list, err := a.Store.Channels(ctx, a.id) // the longest not asked about first
		if err != nil {
			if ctx.Err() == nil {
				a.log.Error("reading the channels failed", "error", err)
			}
			sleep(ctx, a.timing.restart)
			continue
		}
		c.mu.Lock()
		i := slices.IndexFunc(list, func(v store.Channel) bool { return !c.followed[v.ID] })
		c.mu.Unlock()
		var due <-chan time.Time
		if i >= 0 {
			at := last.Add(a.timing.quiet / time.Duration(len(list)))
			if t := time.Unix(list[i].Asked, 0).Add(a.timing.quiet); t.After(at) {
				at = t
			}
			if list[i].Asked == 0 {
				at = time.Now()
			}
			due = time.After(time.Until(at))
		}
		select {
		case <-ctx.Done():
			return
		case <-c.reported:
			continue
		case <-due:
		}
		v := list[i]
		hash, found, err := positions{a.Store, c}.GetChannelAccessHash(ctx, a.id, v.ID)
		if err == nil && found {
			err = manager.TrackChannel(ctx, v.ID, hash, v.Pts)
		} else if err == nil {
			c.settle(v.ID) // nobody can ask about it
		}
		if err != nil && ctx.Err() == nil {
			a.log.Error("following a channel failed", "channel", v.ID, "error", err)
		}
		c.mu.Lock()
		c.followed[v.ID] = true
		c.mu.Unlock()
		last = time.Now()
	}
}

const (
	freezeInterval = 6 * time.Hour
	askInterval    = 10 * time.Minute // for news that do not arrive
)

// watchFreeze asks whether Telegram has frozen the account. Such an account
// still connects and receives messages, so nothing else would tell.
func (a *account) watchFreeze(ctx context.Context, client *telegram.Client) {
	var next time.Time
	for ctx.Err() == nil {
		if v, err := client.API().HelpGetAppConfig(ctx, 0); err == nil {
			if v, ok := v.(*tg.HelpAppConfig); ok {
				a.freeze(telegram.FreezeStateFrom(v.Config))
				a.readConfig(v.Config)
			}
		}
		select {
		case <-ctx.Done():
		case <-a.recheck:
			// The first time at once, but Telegram may say this very often.
			sleep(ctx, time.Until(next))
			next = time.Now().Add(a.timing.recheck)
		case <-time.After(freezeInterval):
		}
	}
}

func (a *account) freeze(f telegram.FreezeState) {
	if !f.Frozen() {
		if a.frozen.Swap(nil) != nil {
			a.log.Info("the account is no longer frozen")
		}
		return
	}
	note := "Telegram has frozen this account since " + f.Since.UTC().Format(time.DateOnly) + "."
	if !f.Until.IsZero() {
		note += " It will be deleted on " + f.Until.UTC().Format(time.DateOnly) + " unless you appeal."
	}
	if f.AppealURL != "" {
		note += " Appeal here: " + f.AppealURL
	}
	if old := a.frozen.Swap(&note); old == nil || *old != note {
		a.log.Error("the account is frozen", "details", note)
	}
}

// working returns the state of a connected account, with a note.
func (a *account) working() (state, note string) {
	if f := a.frozen.Load(); f != nil {
		return store.StateFrozen, *f
	}
	return store.StateOK, ""
}

// timers does what depends on the clock.
func (a *account) timers(ctx context.Context, c *calls) {
	tick := time.NewTicker(a.timing.tick)
	defer tick.Stop()
	last, waited := time.Now(), time.Duration(0) // connected time
	alive, noted := int64(0), time.Time{}
	ended := &endedTimers{asked: map[int64]time.Time{}}
	state, note := "", ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		since := a.connected.Load()
		if passed := step(&last, 2*a.timing.tick); since != 0 {
			waited += passed
		}
		next, why := store.StateConnecting, ""
		if since != 0 || a.frozen.Load() != nil {
			next, why = a.working()
		}
		err := error(nil)
		if next != state || why != note {
			err = a.Store.Update(ctx, func(t *store.Tx) error { return t.SetState(a.id, next, why) })
			if err == nil {
				state, note = next, why
			}
		}
		if since != 0 {
			err = errors.Join(err, a.expireSettled(ctx, c, ended))
		}
		if waited >= time.Minute {
			err = errors.Join(err, a.Store.AddWait(ctx, a.id, int64(waited/time.Second)))
			waited = 0
		}
		if at := c.alive.Load(); at != alive && time.Since(noted) >= time.Minute {
			if e := a.Store.Update(ctx, func(t *store.Tx) error { return t.SetAlive(a.id, at) }); e != nil {
				err = errors.Join(err, e)
			} else {
				alive, noted = at, time.Now()
			}
		}
		if err != nil && ctx.Err() == nil {
			a.log.Error("storing failed", "error", err)
		}
	}
}

// endedTimers is the place of expireSettled between two ticks.
type endedTimers struct {
	last  store.Expired       // the last message that was looked at
	asked map[int64]time.Time // when Telegram was asked about a channel
}

// expireSettled publishes messages whose timer ran out. A message may have been
// edited before, or its timer removed. So first all news of its channel must
// have arrived in this connection. If they have not, Telegram is asked once.
func (a *account) expireSettled(ctx context.Context, c *calls, ended *endedTimers) error {
	list, err := a.Store.Expired(ctx, a.id, time.Now().Unix(), ended.last, expireBatch)
	if err != nil {
		return err
	}
	ended.last = store.Expired{}
	if len(list) == expireBatch {
		ended.last = list[len(list)-1]
	}
	channels := map[int64][]store.Expired{}
	for _, e := range list {
		channels[e.Channel] = append(channels[e.Channel], e)
	}
	asked := ended.asked
	for id, list := range channels {
		c.mu.Lock()
		settled, followed := c.settled[id], c.followed[id] || id == 0
		_, inLine := c.turns[id]
		early := id != 0 && !c.settled[0] // Telegram may still report this channel
		c.mu.Unlock()
		if settled {
			delete(asked, id)
			err = errors.Join(err, a.expire(ctx, a.id, list))
			continue
		}
		before, ok := asked[id]
		if !ok && followed && !early { // the news are probably on their way
			before = time.Now().Add(60*a.timing.tick - askInterval)
			asked[id] = before
		}
		if early || inLine || time.Since(before) < askInterval {
			continue
		}
		asked[id] = time.Now()
		if followed {
			c.ask(ctx, id)
			continue
		}
		err = errors.Join(err, a.Store.Update(ctx, func(t *store.Tx) error { return t.SetAsked(a.id, id, 0) }))
		select {
		case c.reported <- struct{}{}: // see follow
		default:
		}
	}
	return err
}

// register runs once for each login. It notes the current position and the
// channels of the account. Old messages are not loaded.
func (a *account) register(ctx context.Context, api *tg.Client) error {
	if a.session.Listed {
		return nil
	}
	// The position comes first, so that nothing between the two is missed.
	if _, found, err := a.Store.UpdateState(ctx, a.id); err != nil {
		return err
	} else if !found {
		v, err := api.UpdatesGetState(ctx)
		if err != nil {
			return err
		}
		if err := a.Store.Update(ctx, func(t *store.Tx) error {
			return t.PutUpdateState(a.id, store.UpdateState{Pts: v.Pts, Qts: v.Qts, Date: v.Date, Seq: v.Seq})
		}); err != nil {
			return err
		}
	}
	for folder := range 2 { // the main list and the archive
		pages := dialogs.NewIterator(dialogs.QueryFunc(func(ctx context.Context, r dialogs.Request) (tg.MessagesDialogsClass, error) {
			req := &tg.MessagesGetDialogsRequest{OffsetDate: r.OffsetDate, OffsetID: r.OffsetID, OffsetPeer: r.OffsetPeer, Limit: r.Limit}
			req.SetFolderID(folder)
			page, err := api.MessagesGetDialogs(ctx, req)
			if err != nil {
				return nil, err
			}
			return page, a.storeDialogs(ctx, page)
		}), 100)
		for pages.Next(ctx) {
		}
		if err := pages.Err(); err != nil {
			return err
		}
	}
	if err := a.Store.Update(ctx, func(t *store.Tx) error { return t.SetListed(a.session.ID) }); err != nil {
		return err
	}
	a.session.Listed = true
	return nil
}

func (a *account) storeDialogs(ctx context.Context, page tg.MessagesDialogsClass) error {
	p, ok := page.AsModified()
	if !ok {
		return nil
	}
	now := time.Now().Unix()
	ops := a.peers(p.GetUsers(), p.GetChats())
	member := map[int64]bool{}
	for _, c := range p.GetChats() {
		if c, ok := c.(*tg.Channel); ok {
			member[c.ID] = !c.Left && !c.Min
		}
	}
	for _, d := range p.GetDialogs() {
		d, ok := d.(*tg.Dialog)
		if !ok {
			continue
		}
		if peer, ok := d.Peer.(*tg.PeerChannel); ok && member[peer.ChannelID] {
			if pts, ok := d.GetPts(); ok {
				ops = append(ops, func(t *store.Tx) error { return t.AddChannel(a.id, peer.ChannelID, pts, now) })
			}
		}
	}
	return a.Store.Batch(ctx, ops)
}

// peers stores names and access hashes.
func (a *account) peers(users []tg.UserClass, chats []tg.ChatClass) (ops []func(*store.Tx) error) {
	put := func(p store.Peer) {
		ops = append(ops, func(t *store.Tx) error { return t.PutPeer(a.id, p) })
	}
	for _, u := range users {
		if u, ok := u.(*tg.User); ok {
			p := store.Peer{Peer: wire.Peer{Type: wire.User, ID: u.ID, Name: userName(u), Username: username(u.Username, u.Usernames), Bot: u.Bot}}
			if !u.Min { // the hash of a min user does not work in requests
				p.AccessHash = u.AccessHash
			}
			put(p)
		}
	}
	for _, c := range chats {
		switch c := c.(type) {
		case *tg.Chat:
			put(store.Peer{Peer: wire.Peer{Type: wire.Group, ID: c.ID, Name: wire.CleanText(c.Title)}})
		case *tg.ChatForbidden:
			put(store.Peer{Peer: wire.Peer{Type: wire.Group, ID: c.ID, Name: wire.CleanText(c.Title)}})
		case *tg.Channel:
			p := store.Peer{Peer: wire.Peer{Type: wire.Channel, ID: c.ID, Name: wire.CleanText(c.Title), Username: username(c.Username, c.Usernames)}, Forum: c.Forum}
			if !c.Min {
				p.AccessHash = c.AccessHash
			}
			put(p)
		}
	}
	return ops
}

func userName(u *tg.User) string {
	return wire.CleanText(strings.TrimSpace(u.FirstName + " " + u.LastName))
}

func username(one string, several []tg.Username) string {
	if one != "" {
		return one
	}
	for _, u := range several {
		if u.Active {
			return u.Username
		}
	}
	return ""
}

// sessionStorage keeps gotd's session data in the database.
type sessionStorage struct {
	store  *store.Store
	id     int64
	failed func(error)
}

func (s sessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	list, err := s.store.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range list {
		if v.ID == s.id {
			return v.Data, nil
		}
	}
	return nil, session.ErrNotFound
}

func (s sessionStorage) StoreSession(ctx context.Context, data []byte) error {
	err := s.store.Update(ctx, func(t *store.Tx) error { return t.SetSessionData(s.id, data) })
	if err != nil {
		s.failed(err)
	}
	return err
}

// positions gives gotd its place in the updates, and access hashes.
type positions struct {
	s     *store.Store
	calls *calls
}

// moved is called after every change of the common position, which only gotd's
// main loop makes.
func (p positions) moved(err error) error {
	if err == nil {
		p.calls.sign()
		p.calls.stored(0)
	}
	return err
}

func (p positions) GetState(ctx context.Context, user int64) (updates.State, bool, error) {
	v, found, err := p.s.UpdateState(ctx, user)
	return updates.State(v), found, err
}

func (p positions) SetState(ctx context.Context, user int64, v updates.State) error {
	return p.moved(p.s.Update(ctx, func(t *store.Tx) error { return t.PutUpdateState(user, store.UpdateState(v)) }))
}

func (p positions) move(ctx context.Context, user int64, pts, qts, date, seq *int) error {
	return p.moved(p.s.Update(ctx, func(t *store.Tx) error { return t.MoveUpdateState(user, pts, qts, date, seq) }))
}

func (p positions) SetPts(ctx context.Context, user int64, v int) error {
	return p.move(ctx, user, &v, nil, nil, nil)
}

func (p positions) SetQts(ctx context.Context, user int64, v int) error {
	return p.move(ctx, user, nil, &v, nil, nil)
}

func (p positions) SetDate(ctx context.Context, user int64, v int) error {
	return p.move(ctx, user, nil, nil, &v, nil)
}

func (p positions) SetSeq(ctx context.Context, user int64, v int) error {
	return p.move(ctx, user, nil, nil, nil, &v)
}

func (p positions) SetDateSeq(ctx context.Context, user int64, date, seq int) error {
	return p.move(ctx, user, nil, nil, &date, &seq)
}

func (p positions) GetChannelPts(ctx context.Context, user, channel int64) (int, bool, error) {
	return p.s.OneChannelPts(ctx, user, channel)
}

func (p positions) SetChannelPts(ctx context.Context, user, channel int64, pts int) error {
	err := p.s.Update(ctx, func(t *store.Tx) error { return t.PutChannelPts(user, channel, pts) })
	if err == nil {
		p.calls.stored(channel)
	}
	return err
}

// ForEachChannels hides the channels from gotd, which would ask about all of
// them at every start. See account.follow.
func (p positions) ForEachChannels(context.Context, int64, func(ctx context.Context, channel int64, pts int) error) error {
	return nil
}

func (p positions) hash(ctx context.Context, user int64, peer wire.Peer) (int64, bool, error) {
	v, err := p.s.Peer(ctx, user, peer)
	return v.AccessHash, v.AccessHash != 0, err
}

func (p positions) setHash(ctx context.Context, user int64, peer wire.Peer, hash int64) error {
	return p.s.Update(ctx, func(t *store.Tx) error { return t.PutPeer(user, store.Peer{Peer: peer, AccessHash: hash}) })
}

func (p positions) GetChannelAccessHash(ctx context.Context, user, id int64) (int64, bool, error) {
	return p.hash(ctx, user, wire.Peer{Type: wire.Channel, ID: id})
}

func (p positions) SetChannelAccessHash(ctx context.Context, user, id, hash int64) error {
	return p.setHash(ctx, user, wire.Peer{Type: wire.Channel, ID: id}, hash)
}

func (p positions) GetUserAccessHash(ctx context.Context, user, id int64) (int64, bool, error) {
	return p.hash(ctx, user, wire.Peer{Type: wire.User, ID: id})
}

func (p positions) SetUserAccessHash(ctx context.Context, user, id, hash int64) error {
	return p.setHash(ctx, user, wire.Peer{Type: wire.User, ID: id}, hash)
}
