package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"ayugram-server/wire"
)

// Story is a story of the account itself. Times are in Unix seconds.
type Story struct {
	ID      int
	Posted  int64
	Expires int64 // the end of the story. Its list of viewers closes later
	Next    int64 // when to read the viewers

	Unfinished bool // the last reading was interrupted, see SetUnfinished
}

// AddStory notes a story. A known one stays as it is.
func (t *Tx) AddStory(account int64, v Story) error {
	_, err := t.exec("INSERT OR IGNORE INTO stories (account, id, posted, expires, next) VALUES (?, ?, ?, ?, ?)", account, v.ID, v.Posted, v.Expires, v.Next)
	return err
}

// PlanStory sets when to read the viewers the next time. 0 means never again.
func (t *Tx) PlanStory(account int64, id int, next int64) error {
	_, err := t.exec("UPDATE stories SET next = ? WHERE account = ? AND id = ? AND next > 0", next, account, id)
	if err == nil && next == 0 {
		_, err = t.exec("DELETE FROM story_viewers WHERE account = ? AND story = ?", account, id)
	}
	return err
}

// NextStory returns the story whose viewers are read next, or nil.
func (s *Store) NextStory(ctx context.Context, account int64) (*Story, error) {
	var v Story
	err := s.r.QueryRowContext(ctx, `SELECT id, posted, expires, next,
			EXISTS (SELECT 1 FROM story_viewers v WHERE v.account = s.account AND v.story = s.id AND v.user = 0)
		FROM stories s WHERE account = ? AND next > 0 ORDER BY next, id LIMIT 1`, account).
		Scan(&v.ID, &v.Posted, &v.Expires, &v.Next, &v.Unfinished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &v, err
}

// SetUnfinished notes whether more pages of the viewers follow. If they are
// never read, everything has to be read the next time. The note is a viewer
// with the number 0, which nobody has.
func (t *Tx) SetUnfinished(account int64, story int, unfinished bool) error {
	query := "DELETE FROM story_viewers WHERE account = ? AND story = ? AND user = 0"
	if unfinished {
		query = `INSERT OR IGNORE INTO story_viewers (account, story, user, date, reaction)
			SELECT account, id, 0, 0, '' FROM stories WHERE account = ? AND id = ? AND next > 0`
	}
	_, err := t.exec(query, account, story)
	return err
}

// StoryCount sums up the stories of an account.
type StoryCount struct {
	Stories int // with saved viewers
	Viewers int
	Events  int
	Open    int // the viewers are read again
}

func (s *Store) Stories(ctx context.Context, account int64) (c StoryCount, err error) {
	err = s.r.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE viewers > 0), ifnull(sum(viewers), 0), ifnull(sum(events), 0), count(*) FILTER (WHERE next > 0)
		FROM stories WHERE account = ?`, account).Scan(&c.Stories, &c.Viewers, &c.Events, &c.Open)
	return c, err
}

// StoriesAsked returns when Telegram was last asked for the stories of the
// account. 0 means that some may have been missed for a long time.
func (s *Store) StoriesAsked(ctx context.Context, account int64) (at int64, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT stories FROM accounts WHERE user_id = ?", account).Scan(&at)
	return at, err
}

func (t *Tx) SetStoriesAsked(account, at int64) error {
	_, err := t.exec("UPDATE accounts SET stories = ? WHERE user_id = ?", at, account)
	return err
}

// SaveViewers publishes those viewers of a story who are new, or whose time or
// reaction changed. Whoever is missing in the list stays saved. Nothing is
// published any more after the last reading, or if the story was deleted.
func (t *Tx) SaveViewers(account int64, story int, list []wire.Viewer) (news int, err error) {
	var open bool
	if err := t.queryRow("SELECT EXISTS (SELECT 1 FROM stories WHERE account = ? AND id = ? AND next > 0)", account, story).Scan(&open); err != nil || !open {
		return 0, err
	}
	e := wire.Event{Type: wire.Viewed, StoryID: story}
	added := 0
	for _, v := range list {
		var date int64
		var old string
		err := t.queryRow("SELECT date, reaction FROM story_viewers WHERE account = ? AND story = ? AND user = ?", account, story, v.User.ID).Scan(&date, &old)
		known := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		reaction := ""
		if v.Reaction != nil {
			reaction = v.Reaction.Type + " " + v.Reaction.Emoji
			if v.Reaction.EmojiID != 0 {
				reaction = v.Reaction.Type + " " + strconv.FormatInt(v.Reaction.EmojiID, 10)
			}
		}
		if known && (v.Date < date || v.Date == date && reaction == old) {
			continue
		}
		if _, err := t.exec("INSERT OR REPLACE INTO story_viewers (account, story, user, date, reaction) VALUES (?, ?, ?, ?, ?)", account, story, v.User.ID, v.Date, reaction); err != nil {
			return 0, err
		}
		if !known {
			added++
		}
		e.Viewers = append(e.Viewers, v)
	}
	if len(e.Viewers) == 0 {
		return 0, nil
	}
	if _, err := t.exec("UPDATE stories SET viewers = viewers + ?, events = events + 1 WHERE account = ? AND id = ?", added, account, story); err != nil {
		return 0, err
	}
	return len(e.Viewers), t.publish(account, &e)
}
