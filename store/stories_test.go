package store

import (
	"fmt"
	"strings"
	"testing"

	"ayugram-server/wire"
)

func viewer(id, date int64, emoji string) wire.Viewer {
	v := wire.Viewer{User: wire.Peer{Type: wire.User, ID: id}, Date: date}
	if emoji != "" {
		v.Reaction = &wire.Reaction{Type: "emoji", Emoji: emoji}
	}
	return v
}

// Every event carries only what is new, and whoever was seen once stays.
func TestViewers(t *testing.T) {
	s := open(t)
	save := func(list ...wire.Viewer) {
		t.Helper()
		update(t, s, func(tx *Tx) error { _, err := tx.SaveViewers(me, 7, list); return err })
	}
	update(t, s, func(tx *Tx) error { return tx.AddStory(me, Story{ID: 7, Posted: 1, Expires: 100, Next: 50}) })
	save(viewer(1, 10, ""), viewer(2, 11, "A"))
	save(viewer(1, 10, ""), viewer(2, 11, "A"))
	save()
	save(viewer(2, 11, "A"))                                       // the first one is not named any more
	save(viewer(1, 10, "B"), viewer(2, 11, ""), viewer(3, 12, "")) // a new reaction, none any more, a new person
	save(viewer(1, 9, "C"))                                        // an old state
	save(viewer(1, 13, "B"))
	v := viewer(3, 12, "")
	v.Reaction = &wire.Reaction{Type: "custom_emoji", EmojiID: 5}
	save(v)
	got := ""
	for _, e := range events(t, s, me) {
		if e.Type != wire.Viewed || e.StoryID != 7 || e.Message != nil {
			t.Fatal(e)
		}
		for _, v := range e.Viewers {
			got += fmt.Sprintf("%d@%d", v.User.ID, v.Date)
			if v.Reaction != nil {
				got += fmt.Sprint(v.Reaction.Emoji, v.Reaction.EmojiID)
			}
			got += " "
		}
		got += "| "
	}
	if want := "1@10 2@11A0 | 1@10B0 2@11 3@12 | 1@13B0 | 3@125 | "; got != want {
		t.Errorf("%s\ninstead of\n%s", got, want)
	}
	if c, err := s.Stories(bg, me); err != nil || c != (StoryCount{Stories: 1, Viewers: 3, Events: 4, Open: 1}) {
		t.Error(c, err)
	}

	// Its list is closed. The story never comes back.
	update(t, s, func(tx *Tx) error { return tx.PlanStory(me, 7, 0) })
	update(t, s, func(tx *Tx) error { return tx.AddStory(me, Story{ID: 7, Posted: 1, Expires: 100, Next: 50}) })
	update(t, s, func(tx *Tx) error { return tx.PlanStory(me, 7, 60) })
	if next, err := s.NextStory(bg, me); err != nil || next != nil {
		t.Error(next, err)
	}
	save(viewer(1, 13, "B"), viewer(9, 20, ""))
	if n := len(events(t, s, me)); n != 4 {
		t.Error(n)
	}
	if c, err := s.Stories(bg, me); err != nil || c.Viewers != 3 || c.Open != 0 {
		t.Error(c, err)
	}
}

// The largest event that the protocol allows fits into the largest size.
func TestManyViewers(t *testing.T) {
	s := open(t)
	update(t, s, func(tx *Tx) error { return tx.AddStory(me, Story{ID: 7, Posted: 1, Expires: 100, Next: 50}) })
	var list []wire.Viewer
	for i := range int64(500) {
		v := viewer(1e15+i, 2e9, "")
		v.User.Name, v.User.Username = strings.Repeat("\u2028", 129), strings.Repeat("u", 32)
		v.Reaction = &wire.Reaction{Type: "custom_emoji", EmojiID: 1 << 62}
		list = append(list, v)
	}
	update(t, s, func(tx *Tx) error { _, err := tx.SaveViewers(me, 7, list); return err })
	if e := events(t, s, me); len(e) != 1 || len(e[0].Viewers) != 500 {
		t.Error(len(e))
	}
}
