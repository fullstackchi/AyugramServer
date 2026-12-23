package recorder

import (
	"context"
	"time"

	"github.com/gotd/td/tg"

	"ayugram-server/store"
	"ayugram-server/wire"
)

// Telegram names the viewers of a story until some time after its end. They are
// read a few times until then, because the server can be off at the last moment.
const (
	firstReading = time.Hour // after the story was posted
	nextReading  = 8 * time.Hour
	lastReading  = 30 * time.Minute // before the list closes
	readAgain    = time.Hour        // after a failure
	readLast     = 10 * time.Minute // after a failure shortly before the list closes
	viewersPage  = 100

	// viewersPeriod is how long the list stays open after the end of the story,
	// unless Telegram names another time.
	viewersPeriod = 24 * time.Hour

	// Telegram reports a new story only once, and nothing shows that a report
	// was missed. So the server asks for the stories once a day, and after an
	// interruption. An hour is soon enough, see firstReading.
	askStories      = 24 * time.Hour
	askStoriesAgain = time.Hour
	// After a longer absence, a story may have ended meanwhile. Then only the
	// archive names it.
	longAbsence = 6 * time.Hour
)

// planReading returns when to read the viewers of a story the next time after
// now. The zero time means never.
func planReading(posted, closes, now time.Time) time.Time {
	last := closes.Add(-lastReading)
	if !now.Before(last) {
		return time.Time{}
	}
	next := posted.Add(firstReading)
	for !next.After(now) {
		next = next.Add(nextReading)
	}
	if next.After(last) {
		return last
	}
	return next
}

// closes returns when Telegram stops naming the viewers of a story.
func (a *account) closes(expires int64) time.Time {
	period := time.Duration(a.viewersPeriod.Load())
	if period == 0 {
		period = viewersPeriod
	}
	return time.Unix(expires, 0).Add(period)
}

// readConfig notes how long the list of viewers stays open.
func (a *account) readConfig(config tg.JSONValueClass) {
	object, _ := config.(*tg.JSONObject)
	if object == nil {
		return
	}
	for _, v := range object.Value {
		if n, ok := v.Value.(*tg.JSONNumber); ok && v.Key == "story_viewers_expire_period" && n.Value > 0 {
			a.viewersPeriod.Store(int64(min(n.Value, 1e6) * float64(time.Second)))
		}
	}
}

// story notes a story of the account itself, or that it was deleted.
func (a *account) story(s tg.StoryItemClass, now time.Time) func(*store.Tx) error {
	var v store.Story
	switch s := s.(type) {
	case *tg.StoryItem:
		v = store.Story{ID: s.ID, Posted: int64(s.Date), Expires: int64(s.ExpireDate)}
	case *tg.StoryItemSkipped:
		v = store.Story{ID: s.ID, Posted: int64(s.Date), Expires: int64(s.ExpireDate)}
	case *tg.StoryItemDeleted:
		return func(t *store.Tx) error { return t.PlanStory(a.id, s.ID, 0) }
	}
	closes := a.closes(v.Expires)
	if v.ID == 0 || !now.Before(closes) {
		return func(*store.Tx) error { return nil }
	}
	v.Next = now.Unix()
	if first := time.Unix(v.Posted, 0).Add(firstReading); first.After(now) && first.Before(closes) {
		v.Next = first.Unix()
	}
	return func(t *store.Tx) error { return t.AddStory(a.id, v) }
}

// watchViewers reads who viewed the stories of the account, until ctx ends.
func (a *account) watchViewers(ctx context.Context, api *tg.Client) {
	for ; ctx.Err() == nil; sleep(ctx, 30*a.timing.tick) {
		if a.connected.Load() == 0 {
			continue
		}
		v, err := a.Store.NextStory(ctx, a.id)
		if err == nil && v != nil && !time.Unix(v.Next, 0).After(time.Now()) {
			err = a.readViewers(ctx, api, *v)
		}
		if err != nil && ctx.Err() == nil {
			a.log.Error("storing the viewers of a story failed", "error", err)
		}
	}
}

// watchStories looks for stories that Telegram did not report, until ctx ends.
// alive is when the service last followed the account.
func (a *account) watchStories(ctx context.Context, api *tg.Client, alive int64) {
	seen, connected, missed := time.Unix(alive, 0), int64(0), true
	var again time.Time // not before, after a failure
	for ; ctx.Err() == nil; sleep(ctx, 30*a.timing.tick) {
		now, since := time.Now(), a.connected.Load()
		if since == 0 || now.Before(again) {
			continue
		}
		asked, err := a.Store.StoriesAsked(ctx, a.id)
		if err == nil && since != connected {
			if asked != 0 && now.Sub(seen) > longAbsence {
				// Noted, so that a crash does not forget it.
				asked = 0
				err = a.Store.Update(ctx, func(t *store.Tx) error { return t.SetStoriesAsked(a.id, 0) })
			}
			if err == nil {
				connected, missed = since, true
			}
		}
		seen = now
		if passed := now.Sub(time.Unix(asked, 0)); err == nil && (passed >= askStories || missed && passed >= askStoriesAgain) {
			if err = a.findStories(ctx, api, asked == 0); err == nil {
				missed = false
			}
		}
		if err != nil && ctx.Err() == nil {
			a.log.Error("looking for stories failed", "error", err)
			again = now.Add(askStoriesAgain)
		}
	}
}

// lastAlive returns when the service last followed the account.
func (a *account) lastAlive(ctx context.Context) (at int64, err error) {
	accounts, err := a.Store.Accounts(ctx)
	for _, v := range accounts {
		if v.UserID == a.id {
			at = v.Alive
		}
	}
	return at, err
}

// findStories asks for the stories that can be seen now. The archive also has
// those that ended while the server was off. Its first page is enough.
func (a *account) findStories(ctx context.Context, api *tg.Client, archive bool) error {
	now := time.Now()
	active, err := api.StoriesGetPeerStories(ctx, &tg.InputPeerSelf{})
	if err != nil && !refused(err) {
		return err
	}
	var list []tg.StoryItemClass
	if err == nil {
		list = active.Stories.Stories
	}
	if archive {
		page, err := api.StoriesGetStoriesArchive(ctx, &tg.StoriesGetStoriesArchiveRequest{Peer: &tg.InputPeerSelf{}, Limit: 20})
		if err != nil && !refused(err) {
			return err
		}
		if err == nil {
			list = append(list, page.Stories...)
		}
	}
	return a.Store.Update(ctx, func(t *store.Tx) error {
		for _, s := range list {
			if err := a.story(s, now)(t); err != nil {
				return err
			}
		}
		return t.SetStoriesAsked(a.id, now.Unix())
	})
}

// readViewers reads the list of one story and plans the next reading. It stops
// where nothing new comes, because the newest viewers are on top. The last time,
// and after an interrupted reading, it reads everything.
func (a *account) readViewers(ctx context.Context, api *tg.Client, v store.Story) error {
	posted, closes := time.Unix(v.Posted, 0), a.closes(v.Expires)
	if v.Unfinished {
		// If the program keeps ending before everything is read, it must not
		// begin again at every start.
		again := time.Now().Add(readAgain)
		if !again.Before(closes) {
			again = time.Now().Add(readLast)
		}
		if err := a.Store.Update(ctx, func(t *store.Tx) error { return t.PlanStory(a.id, v.ID, again.Unix()) }); err != nil {
			return err
		}
	}
	last := planReading(posted, closes, time.Now()).IsZero()
	req := &tg.StoriesGetStoryViewsListRequest{Peer: &tg.InputPeerSelf{}, ID: v.ID, Limit: viewersPage}
	open, cancel := context.WithDeadline(ctx, closes) // also ends a demanded wait
	defer cancel()
	var failed error
	for seen := map[string]bool{}; open.Err() == nil && !seen[req.Offset]; {
		seen[req.Offset] = true
		page, err := api.StoriesGetStoryViewsList(open, req)
		if err != nil {
			failed = err
			break
		}
		more, err := a.saveViewers(ctx, v.ID, page, last || v.Unfinished)
		if err != nil {
			return err
		}
		if !more {
			break
		}
		req.Offset = page.NextOffset
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A demanded wait can take hours, so the plan begins at the present time.
	now := time.Now()
	next := planReading(posted, closes, now)
	if failed != nil && !refused(failed) || !last && next.IsZero() {
		again := now.Add(readAgain)
		if next.IsZero() {
			again = now.Add(readLast)
		}
		if again.Before(closes) && (next.IsZero() || again.Before(next)) {
			next = again
		}
	}
	at := int64(0)
	if !next.IsZero() {
		at = next.Unix()
	}
	return a.Store.Update(ctx, func(t *store.Tx) error { return t.PlanStory(a.id, v.ID, at) })
}

// saveViewers stores one page, and tells whether to read the next one. all means
// that a page without news is not the end.
func (a *account) saveViewers(ctx context.Context, story int, page *tg.StoriesStoryViewsList, all bool) (more bool, err error) {
	var list []wire.Viewer
	sorted := true // the newest come first
	for _, view := range page.Views {
		view, ok := view.(*tg.StoryView)
		if !ok { // somebody forwarded the story
			continue
		}
		v := wire.Viewer{User: wire.Peer{Type: wire.User, ID: view.UserID}, Date: int64(view.Date)}
		switch r := view.Reaction.(type) {
		case *tg.ReactionEmoji:
			v.Reaction = &wire.Reaction{Type: "emoji", Emoji: r.Emoticon}
		case *tg.ReactionCustomEmoji:
			v.Reaction = &wire.Reaction{Type: "custom_emoji", EmojiID: r.DocumentID}
		}
		if n := len(list); n > 0 && list[n-1].Date < v.Date {
			sorted = false
		}
		list = append(list, v)
	}
	err = a.Store.Update(ctx, func(t *store.Tx) error {
		for _, op := range a.peers(page.Users, page.Chats) {
			if err := op(t); err != nil {
				return err
			}
		}
		for i := range list {
			p, err := t.Peer(a.id, list[i].User)
			if err != nil {
				return err
			}
			list[i].User = p.Peer
		}
		news, err := t.SaveViewers(a.id, story, list)
		if err != nil {
			return err
		}
		more = page.NextOffset != "" && len(page.Views) > 0 && (news > 0 || !sorted || all)
		return t.SetUnfinished(a.id, story, more)
	})
	return more, err
}
