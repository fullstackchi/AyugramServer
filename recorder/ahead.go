package recorder

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"ayugram-server/store"
)

// gotd holds an update back while an earlier one is missing, and throws it away
// when the news from Telegram already cover it. These news do not contain
// messages that were deleted meanwhile. So the content of each update is also
// stored directly. The sorted updates still do everything else, and only they
// move the position.
//
// Updates arrive here in any order, and more than once. New messages are stored
// at once. Changes wait for a moment and are then sorted, because a change that
// overtakes another one would hide its text.
type ahead struct {
	storing sync.Mutex // held while changes are neither waiting nor in the database
	mu      sync.Mutex // protects waiting
	waiting []early
	arrived chan struct{}
}

type early struct {
	update  tg.UpdateClass
	peers   *names
	channel int64 // 0 for private chats and small groups
	pts     int   // the order within the channel
	at      time.Time
	fresh   bool // a new message, not a change
}

// names stores the people and chats that belong to several updates.
type names struct{ ops []func(*store.Tx) error }

// before passes updates on to next, and never waits before that.
func (h *handler) before(next telegram.UpdateHandler) telegram.UpdateHandler {
	return telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		h.look(u)
		return next.Handle(ctx, u)
	})
}

func (h *handler) look(u tg.UpdatesClass) {
	var updates []tg.UpdateClass
	peers := &names{}
	switch u := u.(type) {
	case *tg.Updates:
		updates, peers.ops = u.Updates, h.peers(u.Users, u.Chats)
	case *tg.UpdatesCombined:
		updates, peers.ops = u.Updates, h.peers(u.Users, u.Chats)
	case *tg.UpdateShort:
		updates = []tg.UpdateClass{u.Update}
	}
	var list []early
	for _, u := range updates {
		e := early{update: u, peers: peers, at: time.Now()}
		switch u.(type) {
		case *tg.UpdateNewMessage, *tg.UpdateNewChannelMessage:
			e.fresh = true
		case *tg.UpdateEditMessage, *tg.UpdateEditChannelMessage, *tg.UpdateDeleteMessages, *tg.UpdateDeleteChannelMessages:
		default:
			continue
		}
		if channel, pts, _, ok, _ := tg.IsChannelPtsUpdate(u); ok {
			e.channel, e.pts = channel, pts
		} else if pts, _, ok := tg.IsPtsUpdate(u); ok {
			e.pts = pts
		}
		list = append(list, e)
	}
	if len(list) == 0 {
		return
	}
	h.ahead.mu.Lock()
	h.ahead.waiting = append(h.ahead.waiting, list...)
	h.ahead.mu.Unlock()
	select {
	case h.ahead.arrived <- struct{}{}:
	default:
	}
}

// inOrder sorts changes, and returns what stores the names in them.
func inOrder(list []early) (ops []func(*store.Tx) error) {
	slices.SortStableFunc(list, func(a, b early) int { return cmp.Compare(a.pts, b.pts) })
	done := map[*names]bool{}
	for _, e := range list {
		if !done[e.peers] {
			done[e.peers] = true
			ops = append(ops, e.peers.ops...)
		}
	}
	return ops
}

// overtaken returns what has to be stored before some messages are deleted:
// their changes that are still waiting. The news from Telegram may contain only
// the deletion, and after it the last text could not be stored any more. The
// changes also go on waiting, and then nothing is left to do for them.
func (h *handler) overtaken(channel int64, ids []int) []func(*store.Tx) error {
	h.ahead.storing.Lock() // what storeEarly has taken is in the database after this
	defer h.ahead.storing.Unlock()
	h.ahead.mu.Lock()
	defer h.ahead.mu.Unlock()
	var list []early
	for _, e := range h.ahead.waiting {
		if m := message(e.update); m != nil && e.channel == channel && slices.Contains(ids, m.ID) {
			list = append(list, e)
		}
	}
	ops := inOrder(list)
	for _, e := range list {
		m := message(e.update)
		ops = append(ops, func(t *store.Tx) error {
			missing, _, err := t.Missing(h.id, barePeer(m.PeerID), m.ID, int64(m.EditDate))
			if err != nil || !missing {
				return err
			}
			return h.save(t, m, e.at.Unix())
		})
	}
	return ops
}

// storeAhead runs until ctx is done, and then stores what is left.
func (h *handler) storeAhead(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-h.ahead.arrived:
			h.storeEarly(ctx, h.timing.tick)
		case <-time.After(h.timing.tick):
			h.storeEarly(ctx, h.timing.tick)
		}
	}
	h.storeEarly(context.WithoutCancel(ctx), 0)
}

// storeEarly stores new messages, and changes that are older than pause,
// together with everything that comes before these.
func (h *handler) storeEarly(ctx context.Context, pause time.Duration) {
	h.ahead.storing.Lock()
	defer h.ahead.storing.Unlock()
	h.ahead.mu.Lock()
	last := map[int64]int{} // by channel
	for _, e := range h.ahead.waiting {
		if !e.fresh && time.Since(e.at) >= pause {
			last[e.channel] = max(last[e.channel], e.pts)
		}
	}
	var due, later []early
	for _, e := range h.ahead.waiting {
		if e.fresh || time.Since(e.at) >= pause || e.pts < last[e.channel] {
			due = append(due, e)
		} else {
			later = append(later, e)
		}
	}
	h.ahead.waiting = later
	h.ahead.mu.Unlock()
	if len(due) == 0 {
		return
	}
	ops := inOrder(due)
	var deletions []func(*store.Tx) error
	again := map[int]bool{}
	for i, e := range due {
		switch u := e.update.(type) {
		case *tg.UpdateDeleteMessages:
			ops = append(ops, h.remove(0, u.Messages, e.at.Unix())...)
			continue
		case *tg.UpdateDeleteChannelMessages:
			ops = append(ops, h.remove(u.ChannelID, u.Messages, e.at.Unix())...)
			continue
		}
		m := message(e.update)
		if m == nil {
			continue
		}
		chat := barePeer(m.PeerID)
		ops = append(ops, func(t *store.Tx) error {
			unknown, gone, err := t.Missing(h.id, chat, m.ID, int64(m.EditDate))
			if err != nil || !unknown {
				return err
			}
			if gone && e.fresh && pause > 0 { // its last edit may follow
				again[i] = true
				return nil
			}
			return h.save(t, m, e.at.Unix())
		})
		deletions = append(deletions, func(t *store.Tx) error { return t.DeleteGone(h.id, chat, m.ID) })
	}
	err := h.Store.Batch(ctx, append(ops, deletions...))
	if err != nil && ctx.Err() == nil {
		h.log.Error("storing updates early failed", "error", err)
	}
	h.ahead.mu.Lock()
	for i, e := range due {
		if err != nil || again[i] {
			e.fresh = false
			h.ahead.waiting = append(h.ahead.waiting, e)
		}
	}
	h.ahead.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}
