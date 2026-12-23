package recorder

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"ayugram-server/store"
	"ayugram-server/wire"
)

// handler stores updates. gotd moves its position only after Handle returned
// without an error, and otherwise delivers the same updates again.
type handler struct {
	*account
	api   *tg.Client
	calls *calls
	ahead ahead
}

func newHandler(a *account, api *tg.Client, c *calls) *handler {
	return &handler{account: a, api: api, calls: c, ahead: ahead{arrived: make(chan struct{}, 1)}}
}

// message returns nil if the update has no message, or only a service message.
func message(u tg.UpdateClass) *tg.Message {
	var m tg.MessageClass
	switch u := u.(type) {
	case *tg.UpdateNewMessage:
		m = u.Message
	case *tg.UpdateNewChannelMessage:
		m = u.Message
	case *tg.UpdateEditMessage:
		m = u.Message
	case *tg.UpdateEditChannelMessage:
		m = u.Message
	}
	out, _ := m.(*tg.Message)
	return out
}

func (h *handler) remove(channel int64, ids []int, at int64) (ops []func(*store.Tx) error) {
	for _, id := range ids {
		ops = append(ops, func(t *store.Tx) error { return t.Delete(h.id, channel, []int{id}, at) })
	}
	return ops
}

func (h *handler) Handle(ctx context.Context, u tg.UpdatesClass) error {
	var list []tg.UpdateClass
	var ops []func(*store.Tx) error
	switch u := u.(type) {
	case *tg.Updates:
		list, ops = u.Updates, h.peers(u.Users, u.Chats)
	case *tg.UpdatesCombined:
		list, ops = u.Updates, h.peers(u.Users, u.Chats)
	default:
		// Short forms, only until the manager runs. It then asks for everything
		// since the stored position, so nothing is lost.
		return nil
	}
	now := time.Now().Unix()
	destroy := func(channel int64, ids []int, at int64) {
		if at == 0 {
			at = now
		}
		for _, id := range ids {
			ops = append(ops, func(t *store.Tx) error { return t.Destroy(h.id, channel, id, at) })
		}
	}
	for _, u := range list {
		switch u := u.(type) {
		case *tg.UpdateDeleteMessages:
			ops = append(ops, h.overtaken(0, u.Messages)...)
			ops = append(ops, h.remove(0, u.Messages, now)...)
		case *tg.UpdateDeleteChannelMessages:
			ops = append(ops, h.overtaken(u.ChannelID, u.Messages)...)
			ops = append(ops, h.remove(u.ChannelID, u.Messages, now)...)
		case *tg.UpdateReadMessagesContents:
			destroy(0, u.Messages, int64(u.Date))
		case *tg.UpdateConfig:
			select {
			case h.recheck <- struct{}{}:
			default:
			}
		case *tg.UpdateStory:
			if p, ok := u.Peer.(*tg.PeerUser); ok && p.UserID == h.id {
				ops = append(ops, h.story(u.Story, time.Now()))
			}
		case *tg.UpdateChannelReadMessagesContents:
			destroy(u.ChannelID, u.Messages, 0)
		}
		if m := message(u); m != nil {
			ops = append(ops, func(t *store.Tx) error { return h.save(t, m, now) })
		}
	}
	if err := h.Store.Batch(ctx, ops); err != nil {
		return fmt.Errorf("store updates: %w", err)
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return nil
}

func (h *handler) save(t *store.Tx, m *tg.Message, now int64) error {
	c := converter{
		self: h.id, limits: &h.Limits,
		peer:  func(p wire.Peer) (store.Peer, error) { return t.Peer(h.id, p) },
		known: func(chat wire.Peer, id int) (*wire.Message, error) { return t.Current(h.id, chat, id) },
	}
	out := c.message(m)
	if c.err != nil {
		return c.err
	}
	before, err := t.Current(h.id, out.Chat, m.ID)
	if err != nil {
		return err
	}
	if err := t.Save(h.id, out, m.EditHide, now); err != nil {
		return err
	}
	var expires int64
	if m.TTLPeriod > 0 {
		expires = int64(m.Date) + int64(m.TTLPeriod)
	}
	if err := t.SetExpiry(h.id, out.Chat, m.ID, expires); err != nil {
		return err
	}
	for _, s := range c.sources {
		if err := t.AddSource(h.id, s); err != nil {
			return err
		}
	}
	// The same version comes more than once. The rest is only fetched once.
	if shortened(m) && (before == nil || int64(m.EditDate) > before.LastEditDate) {
		return t.AddShortened(h.id, out.Chat, m.ID)
	}
	return nil
}

// shortened tells whether Telegram sent only the beginning of a rich message.
func shortened(m *tg.Message) bool {
	r, ok := m.GetRichMessage()
	return ok && r.Part
}

// lengthen fetches the rest of the shortened messages.
func (h *handler) lengthen(ctx context.Context) {
	for ctx.Err() == nil {
		v, err := h.Store.NextShortened(ctx, h.id, time.Now().Unix())
		if err == nil && v != nil {
			err = h.lengthenOne(ctx, *v)
		}
		if err != nil && ctx.Err() == nil {
			h.log.Error("completing a long message failed", "error", err)
		}
		if err != nil || v == nil {
			sleep(ctx, 2*h.timing.tick)
		}
	}
}

// lengthenOne gives up when Telegram refuses, or after many failures. Then the
// beginning is better than nothing. An error concerns the database.
func (h *handler) lengthenOne(ctx context.Context, v store.Shortened) error {
	m, err := whole(ctx, h.Store, h.api, h.id, v.Chat, v.ID)
	if ctx.Err() != nil {
		return nil
	}
	return h.Store.Update(ctx, func(t *store.Tx) error {
		if err != nil && !refused(err) && v.Attempts+1 < maxAttempts {
			return t.PostponeShortened(h.id, v, time.Now().Add(min(h.timing.retry<<v.Attempts, time.Hour)).Unix())
		}
		if err := t.DropShortened(h.id, v); err != nil || m == nil || shortened(m) {
			return err
		}
		return h.save(t, m, time.Now().Unix())
	})
}

// gap receives the newest messages of a channel in which too much happened. Its
// position has already moved, so this is the only chance to store them.
func (h *handler) gap(ctx context.Context, g updates.ChannelGap) {
	h.log.Warn("too much happened in a channel while the server was away, some changes are lost", "channel", g.ChannelID)
	u := &tg.Updates{Users: g.Users, Chats: g.Chats}
	for _, m := range g.Messages {
		u.Updates = append(u.Updates, &tg.UpdateNewChannelMessage{Message: m})
	}
	for try := range 5 {
		err := h.Handle(ctx, u)
		if err == nil {
			h.calls.settle(g.ChannelID)
			return
		}
		if ctx.Err() != nil {
			return
		}
		h.log.Error("storing the newest messages of a channel failed", "channel", g.ChannelID, "error", err)
		if sleep(ctx, time.Second<<try) != nil {
			return
		}
	}
}

// whole fetches a rich message that Telegram has shortened. The result is nil
// if the message no longer exists.
func whole(ctx context.Context, s *store.Store, api *tg.Client, account int64, chat wire.Peer, id int) (*tg.Message, error) {
	peer, err := inputPeer(ctx, s, account, chat)
	if err != nil {
		return nil, err
	}
	res, err := api.MessagesGetRichMessage(ctx, &tg.MessagesGetRichMessageRequest{Peer: peer, ID: id})
	if err != nil {
		return nil, err
	}
	return pick(res, id), nil
}

// pick returns nil if the message no longer exists.
func pick(res tg.MessagesMessagesClass, id int) *tg.Message {
	list, ok := res.AsModified()
	if !ok {
		return nil
	}
	for _, m := range list.GetMessages() {
		if m, ok := m.(*tg.Message); ok && m.ID == id {
			return m
		}
	}
	return nil
}

var errNoHash = errors.New("no access hash is known")

func inputPeer(ctx context.Context, s *store.Store, account int64, p wire.Peer) (tg.InputPeerClass, error) {
	if p.Type == wire.Group {
		return &tg.InputPeerChat{ChatID: p.ID}, nil
	}
	if p.Type == wire.User && p.ID == account {
		return &tg.InputPeerSelf{}, nil
	}
	v, err := s.Peer(ctx, account, p)
	if err != nil {
		return nil, err
	}
	if v.AccessHash == 0 {
		return nil, errNoHash
	}
	if p.Type == wire.User {
		return &tg.InputPeerUser{UserID: p.ID, AccessHash: v.AccessHash}, nil
	}
	return &tg.InputPeerChannel{ChannelID: p.ID, AccessHash: v.AccessHash}, nil
}
