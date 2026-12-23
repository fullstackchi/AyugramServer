package recorder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"ayugram-server/faketg"
	"ayugram-server/store"
	"ayugram-server/wire"
)

func TestPlanReading(t *testing.T) {
	posted := time.Unix(1_800_000_000, 0)
	plan := func(open time.Duration) (list []string) {
		for at := posted; ; {
			if at = planReading(posted, posted.Add(open), at); at.IsZero() {
				return list
			}
			list = append(list, at.Sub(posted).String())
		}
	}
	for open, want := range map[time.Duration]string{
		48 * time.Hour:   "[1h0m0s 9h0m0s 17h0m0s 25h0m0s 33h0m0s 41h0m0s 47h30m0s]",
		30 * time.Hour:   "[1h0m0s 9h0m0s 17h0m0s 25h0m0s 29h30m0s]", // 6 hours, with Premium
		time.Hour:        "[30m0s]",
		10 * time.Minute: "[]",
	} {
		if got := fmt.Sprint(plan(open)); got != want {
			t.Errorf("open for %v: %s instead of %s", open, got, want)
		}
	}
}

func view(user int64, at time.Time, emoji string) *tg.StoryView {
	v := &tg.StoryView{UserID: user, Date: int(at.Unix())}
	if emoji != "" {
		v.SetReaction(&tg.ReactionEmoji{Emoticon: emoji})
	}
	return v
}

// storyTelegram answers the calls about stories in artificial time.
type storyTelegram struct {
	stories []*faketg.Story
	mu      sync.Mutex
	calls   map[string]int
	limit   int // the largest page that it gives
	err     error
	cut     bool // the next request for a second page fails
}

func (f *storyTelegram) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[telegram.MethodName(in)]++
	if f.err != nil {
		return f.err
	}
	if in, ok := in.(*tg.StoriesGetStoryViewsListRequest); ok && in.Offset != "" && f.cut {
		f.cut = false
		return rpc(500, "BROKEN")
	}
	item := func(s *faketg.Story) tg.StoryItemClass {
		return &tg.StoryItem{ID: s.ID, Date: int(s.Posted.Unix()), ExpireDate: int(s.Expires.Unix())}
	}
	switch in := in.(type) {
	case *tg.StoriesGetPeerStoriesRequest:
		for _, s := range f.stories {
			if time.Now().Before(s.Expires) && !time.Now().Before(s.Posted) {
				out := out.(*tg.StoriesPeerStories)
				out.Stories.Stories = append(out.Stories.Stories, item(s))
			}
		}
	case *tg.StoriesGetStoriesArchiveRequest:
		for _, s := range f.stories {
			if !time.Now().Before(s.Posted) {
				out := out.(*tg.StoriesStories)
				out.Stories = append(out.Stories, item(s))
			}
		}
	case *tg.StoriesGetStoryViewsListRequest:
		out, begin := out.(*tg.StoriesStoryViewsList), 0
		fmt.Sscan(in.Offset, &begin)
		for _, s := range f.stories {
			if s.ID != in.ID || !time.Now().Before(s.Expires.Add(faketg.ViewersPeriod)) {
				continue
			}
			end := min(begin+min(in.Limit, f.limit), len(s.Viewers))
			for _, v := range s.Viewers[begin:end] {
				out.Views = append(out.Views, v)
			}
			if end < len(s.Viewers) {
				out.NextOffset = fmt.Sprint(end)
			}
		}
	default:
		return errors.New("unexpected call")
	}
	return nil
}

// followStories follows only the stories of an account that is always connected.
func followStories(t *testing.T, s *store.Store, f *storyTelegram, alive int64) (a *account, stop func()) {
	v := &Service{Store: s, Log: slog.New(slog.DiscardHandler), timing: timing{pace: pace, tick: time.Second, restart: 5 * time.Second}}
	a = newAccount(v, store.Session{Account: 1000})
	a.connected.Store(time.Now().Unix())
	p, err := v.pacer(bg, 1000)
	if err != nil {
		t.Fatal(err)
	}
	c := newCalls(p, func(method string) time.Duration { return pace(method, time.Time{}) }, quietChannel)
	ctx, cancel := context.WithCancel(bg)
	var all sync.WaitGroup
	all.Go(func() { a.watchStories(ctx, tg.NewClient(c.Handle(f)), alive) })
	all.Go(func() { a.watchViewers(ctx, tg.NewClient(c.Handle(f))) })
	return a, func() { cancel(); all.Wait() }
}

func openAccount(t *testing.T, dir string) *store.Store {
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(bg, func(t *store.Tx) error { return t.PutAccount(1000, "", store.StateOK) }); err != nil {
		t.Fatal(err)
	}
	return s
}

// viewers returns who is in the log, by story.
func viewers(t testing.TB, s *store.Store) map[int]map[int64]bool {
	out := map[int]map[int64]bool{}
	for _, e := range events(t, s, 1000) {
		for _, v := range e.Viewers {
			if out[e.StoryID] == nil {
				out[e.StoryID] = map[int64]bool{}
			}
			if out[e.StoryID][v.User.ID] {
				t.Errorf("viewer %d of story %d twice", v.User.ID, e.StoryID)
			}
			out[e.StoryID][v.User.ID] = true
		}
	}
	return out
}

// TestStoryRequests plays through some days, and measures how many requests
// the stories need. Everybody who came before the last reading is saved.
func TestStoryRequests(t *testing.T) {
	for _, v := range []struct {
		perDay, viewers int
		most            float64 // requests about viewers for each story
	}{{1, 80, 7}, {1, 1000, 37}, {5, 80, 7}} {
		dir := t.TempDir()
		t.Run(fmt.Sprintf("%d stories a day, %d viewers", v.perDay, v.viewers), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := openAccount(t, dir)
				defer s.Close()
				f := &storyTelegram{calls: map[string]int{}, limit: 100}
				const days = 3
				begin := time.Now()
				a, stop := followStories(t, s, f, 0)
				defer stop()
				n := 0
				for h := range (days + 3) * 24 {
					if h < days*24 && h%(24/v.perDay) == 0 && n < days*v.perDay {
						n++
						story := &faketg.Story{ID: n, Posted: time.Now(), Expires: time.Now().Add(24 * time.Hour)}
						f.stories = append(f.stories, story)
						op := a.story(&tg.StoryItem{ID: n, Date: int(story.Posted.Unix()), ExpireDate: int(story.Expires.Unix())}, time.Now())
						if err := s.Update(bg, op); err != nil {
							t.Fatal(err)
						}
					}
					for _, story := range f.stories { // most people come soon
						age := time.Since(story.Posted).Hours()
						for len(story.Viewers) < v.viewers && float64(len(story.Viewers)) < float64(v.viewers)*min(1, (age+1)/40) {
							story.Viewers = append([]*tg.StoryView{view(int64(5000+len(story.Viewers)), time.Now(), "")}, story.Viewers...)
						}
					}
					time.Sleep(time.Hour)
				}
				got := viewers(t, s)
				for _, story := range f.stories {
					if len(got[story.ID]) != v.viewers {
						t.Errorf("story %d: %d viewers", story.ID, len(got[story.ID]))
					}
				}
				per := float64(f.calls["stories.getStoryViewsList"]) / float64(n)
				all := 0
				for _, c := range f.calls {
					all += c
				}
				t.Logf("%.1f requests for each story; %d requests in %.0f days: %v", per, all, time.Since(begin).Hours()/24, f.calls)
				if per > v.most || f.calls["stories.getPeerStories"] > days+4 || f.calls["stories.getStoriesArchive"] != 1 {
					t.Error("too many requests")
				}
			})
		})
	}
}

// The server is off while a story is posted and ends. The archive names it.
func TestStoryWhileOff(t *testing.T) {
	for _, off := range []time.Duration{2 * time.Hour, 30 * time.Hour} {
		dir := t.TempDir()
		t.Run(off.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := openAccount(t, dir)
				defer s.Close()
				f := &storyTelegram{calls: map[string]int{}, limit: 100}
				_, stop := followStories(t, s, f, 0)
				time.Sleep(3 * time.Hour)
				stop()
				alive := time.Now().Unix()
				f.stories = []*faketg.Story{
					{ID: 1, Posted: time.Now().Add(-60 * 24 * time.Hour), Expires: time.Now().Add(-59 * 24 * time.Hour), Viewers: []*tg.StoryView{view(1, time.Now(), "")}},
					{ID: 2, Posted: time.Now().Add(time.Minute), Expires: time.Now().Add(24 * time.Hour), Viewers: []*tg.StoryView{view(2, time.Now(), "❤")}},
				}
				time.Sleep(off)
				_, stop = followStories(t, s, f, alive)
				time.Sleep(time.Hour)
				stop()
				if got := fmt.Sprint(viewers(t, s)); got != "map[2:map[2:true]]" {
					t.Error(got)
				}
				want := 1 // at the very first start
				if off > longAbsence {
					want = 2
				}
				if n := f.calls["stories.getStoriesArchive"]; n != want {
					t.Errorf("asked %d times for the archive, want %d", n, want)
				}
			})
		})
	}
}

// A reading ends after the first page. The next one must not stop there because
// this page has nothing new, also after a restart.
func TestStoryInterrupted(t *testing.T) {
	s := openAccount(t, t.TempDir())
	defer s.Close()
	synctest.Test(t, func(t *testing.T) {
		story := &faketg.Story{ID: 1, Posted: time.Now(), Expires: time.Now().Add(24 * time.Hour)}
		for i := range 350 {
			story.Viewers = append(story.Viewers, view(int64(5000+i), time.Now(), ""))
		}
		if err := s.Update(bg, func(t *store.Tx) error {
			return errors.Join(t.SetStoriesAsked(1000, time.Now().Unix()),
				t.AddStory(1000, store.Story{ID: 1, Posted: story.Posted.Unix(), Expires: story.Expires.Unix(), Next: time.Now().Add(time.Hour).Unix()}))
		}); err != nil {
			t.Fatal(err)
		}
		f := &storyTelegram{calls: map[string]int{}, limit: 100, stories: []*faketg.Story{story}, cut: true}
		_, stop := followStories(t, s, f, time.Now().Unix())
		time.Sleep(90 * time.Minute)
		stop()
		if n := len(viewers(t, s)[1]); n != 100 {
			t.Fatalf("%d viewers after the interruption", n)
		}
		if c, err := s.Stories(bg, 1000); err != nil || c.Viewers != 100 || c.Events != 1 {
			t.Errorf("%+v %v", c, err)
		}
		_, stop = followStories(t, s, f, time.Now().Unix())
		time.Sleep(2 * time.Hour)
		if n := len(viewers(t, s)[1]); n != 350 {
			t.Errorf("%d viewers after the next reading", n)
		}
		// From now on, one page is enough again.
		before := f.calls["stories.getStoryViewsList"]
		time.Sleep(8 * time.Hour)
		stop()
		if n := f.calls["stories.getStoryViewsList"] - before; n != 1 {
			t.Errorf("%d requests although nothing is new", n)
		}
	})
}

// The program ends again and again before it has read the whole list.
func TestStoryRestartLoop(t *testing.T) {
	for name, v := range map[string]struct {
		left time.Duration // until the list closes
		most int
	}{"long": {47 * time.Hour, 60}, "at the end": {50 * time.Minute, 50}} {
		dir := t.TempDir()
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := openAccount(t, dir)
				defer s.Close()
				closes := time.Now().Add(v.left)
				story := &faketg.Story{ID: 1, Posted: closes.Add(-48 * time.Hour), Expires: closes.Add(-24 * time.Hour)}
				for i := range 1000 {
					story.Viewers = append(story.Viewers, view(int64(5000+i), time.Now(), ""))
				}
				if err := s.Update(bg, func(t *store.Tx) error {
					return errors.Join(t.SetStoriesAsked(1000, time.Now().Unix()),
						t.AddStory(1000, store.Story{ID: 1, Posted: story.Posted.Unix(), Expires: story.Expires.Unix(), Next: time.Now().Unix()}))
				}); err != nil {
					t.Fatal(err)
				}
				f := &storyTelegram{calls: map[string]int{}, limit: 100, stories: []*faketg.Story{story}}
				for end := time.Now().Add(6 * time.Hour); time.Now().Before(end); {
					_, stop := followStories(t, s, f, time.Now().Unix())
					time.Sleep(12 * time.Second)
					stop()
				}
				n := f.calls["stories.getStoryViewsList"]
				t.Logf("%d requests in 6 hours", n)
				if n > v.most {
					t.Error("too many requests")
				}
				if n := len(viewers(t, s)[1]); n < 500 {
					t.Errorf("%d viewers", n)
				}
			})
		})
	}
}

// Telegram refuses, or fails, all the time. That must not cost many requests.
func TestStoryFailures(t *testing.T) {
	for name, v := range map[string]struct {
		err  error
		most int
	}{"refused": {rpc(400, "STORY_ID_INVALID"), 10}, "fault": {rpc(500, "BROKEN"), 48*2 + 10}, "flood": {rpc(420, "FLOOD_WAIT_7200"), 2 * 26}} {
		dir := t.TempDir()
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := openAccount(t, dir)
				defer s.Close()
				if err := s.Update(bg, func(t *store.Tx) error {
					return errors.Join(t.SetStoriesAsked(1000, time.Now().Unix()),
						t.AddStory(1000, store.Story{ID: 1, Posted: time.Now().Unix(), Expires: time.Now().Add(24 * time.Hour).Unix(), Next: time.Now().Add(time.Hour).Unix()}))
				}); err != nil {
					t.Fatal(err)
				}
				f := &storyTelegram{calls: map[string]int{}, limit: 100, err: v.err}
				_, stop := followStories(t, s, f, time.Now().Unix())
				time.Sleep(51 * time.Hour)
				stop()
				n := 0
				for _, c := range f.calls {
					n += c
				}
				t.Log(f.calls)
				if n > v.most {
					t.Errorf("%d requests in two days: %v", n, f.calls)
				}
				if next, err := s.NextStory(bg, 1000); err != nil || next != nil {
					t.Error("the closed story is still read:", next, err)
				}
			})
		})
	}
}

// The whole way over real connections: a story from before the start, one that
// is posted now, people whom nobody knows, and what the owner sees.
func TestStories(t *testing.T) {
	t.Parallel()
	f, p, s := setup(t)
	now := time.Now()
	f.Mu.Lock()
	p.Stories = []*faketg.Story{
		{ID: 3, Posted: now.Add(-90 * time.Hour), Expires: now.Add(-66 * time.Hour), Viewers: []*tg.StoryView{view(alice, now, "❤")}},
		{ID: 4, Posted: now.Add(-30 * time.Hour), Expires: now.Add(-6 * time.Hour), Viewers: []*tg.StoryView{view(alice, now.Add(-7*time.Hour), "❤"), view(77, now.Add(-8*time.Hour), "")}},
	}
	f.Mu.Unlock()
	if _, err := f.login(s, script(t, io.Discard, phone, "12345")); err != nil {
		t.Fatal(err)
	}
	r := start(t, f, s, nil)
	ready(t, f, s, 1000)
	eventually(t, "the viewers of the story that has ended", func() bool { return len(events(t, s, 1000)) == 1 })
	e := events(t, s, 1000)[0]
	if e.StoryID != 4 || len(e.Viewers) != 2 || e.Viewers[0].User != (wire.Peer{Type: wire.User, ID: alice, Name: "Alice Smith", Username: "alice"}) ||
		*e.Viewers[0].Reaction != (wire.Reaction{Type: "emoji", Emoji: "❤"}) || e.Viewers[1].User.ID != 77 || e.Viewers[1].User.Name != "" || e.Viewers[1].Reaction != nil {
		t.Errorf("%+v", e)
	}
	// Posted on the phone. It is read for the first time in an hour.
	f.Post(p, &faketg.Story{ID: 5, Posted: time.Now(), Expires: time.Now().Add(24 * time.Hour)})
	eventually(t, "the new story", func() bool { c, _ := s.Stories(bg, 1000); return c.Open == 2 })
	f.Mu.Lock()
	f.Push(p, &tg.UpdateStory{Peer: &tg.PeerUser{UserID: alice}, Story: &tg.StoryItem{ID: 6, Date: int(now.Unix()), ExpireDate: int(now.Unix()) + 86400, Media: &tg.MessageMediaEmpty{}}})
	f.Push(p, &tg.UpdateStory{Peer: &tg.PeerUser{UserID: 1000}, Story: &tg.StoryItemDeleted{ID: 5}})
	f.Mu.Unlock()
	eventually(t, "the deleted story", func() bool { c, _ := s.Stories(bg, 1000); return c.Open == 1 })
	r.stop()
	if n := f.Count("stories.getStoryViewsList"); n != 1 {
		t.Errorf("asked %d times for viewers", n)
	}
	if strings.Contains(r.logs.String(), "level=ERROR") {
		t.Error(r.logs.String())
	}
}
