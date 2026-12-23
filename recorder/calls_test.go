package recorder

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"

	"ayugram-server/store"
)

// Every method of the API goes through both lists. Only the listed ones pass.
func TestOnlyListedCalls(t *testing.T) {
	methods, refused := 0, 0
	passed := map[string]bool{}
	next := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, _ bin.Decoder) error {
		passed[telegram.MethodName(input)] = true
		return nil
	})
	for _, list := range [][]string{recording, signingIn} {
		clear(passed)
		call := only(list).Handle(next)
		for _, create := range tg.TypesConstructorMap() {
			input := create()
			name := input.(interface{ TypeName() string }).TypeName()
			methods++
			err := call(context.Background(), input, nil)
			if (err == nil) != slices.Contains(list, name) {
				t.Errorf("%s: %v", name, err)
			}
			if err != nil {
				refused++
			}
			// Hidden in a wrapper it must not pass either.
			if in, ok := input.(bin.Object); ok && !slices.Contains(list, name) {
				for _, wrapped := range []bin.Encoder{
					&tg.InvokeWithLayerRequest{Layer: 1, Query: in}, &tg.InvokeWithoutUpdatesRequest{Query: in},
					&tg.InvokeAfterMsgRequest{Query: &tg.InvokeWithLayerRequest{Query: in}},
				} {
					if call(context.Background(), wrapped, nil) == nil {
						t.Errorf("%s passes inside %T", name, wrapped)
					}
				}
			}
		}
		for _, name := range list {
			if !passed[name] {
				t.Errorf("%s is in the list but does not exist", name)
			}
		}
	}
	if methods < 2000 || refused == 0 {
		t.Errorf("only %d types were tried", methods)
	}
	t.Logf("%d types tried, %d refused", methods, refused)

	// The ones that other people or devices would notice.
	for _, name := range []string{
		"account.updateStatus", "messages.readHistory", "channels.readHistory", "messages.readMessageContents",
		"channels.readMessageContents", "messages.getMessagesViews", "messages.setTyping", "messages.readDiscussion",
		"messages.readMentions", "messages.readReactions", "stories.readStories", "stories.incrementStoryViews",
		"messages.receivedMessages", "messages.sendMessage", "messages.deleteMessages", "auth.signUp", "account.deleteAccount",
	} {
		if slices.Contains(recording, name) || slices.Contains(signingIn, name) {
			t.Errorf("%s must never be allowed", name)
		}
	}
}

func testCalls(t testing.TB, s *store.Store, interval time.Duration) (*calls, *logs) {
	log, lines := newLog(t)
	p, err := (&Service{Store: s, Log: log}).pacer(bg, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return newCalls(p, func(string) time.Duration { return interval }, quietChannel), lines
}

func TestPacer(t *testing.T) {
	s := openStore(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		const gap = 100 * time.Millisecond
		c, lines := testCalls(t, s, gap)
		begin := time.Now()
		var times []time.Duration
		answers := []error{nil, rpc(420, "FLOOD_WAIT_1"), nil, nil}
		call := c.Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
			times = append(times, time.Since(begin))
			err := answers[0]
			answers = answers[1:]
			return err
		}))
		for range 3 {
			if err := call(bg, &tg.UpdatesGetStateRequest{}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if want := []time.Duration{0, gap, gap + 2*time.Second, 2*gap + 2*time.Second}; !slices.Equal(times, want) {
			t.Error(times)
		}
		if !strings.Contains(lines.String(), "updates.getState") {
			t.Error("a demanded wait is not in the log")
		}

		// Stopping the server must not wait for hours.
		ctx, cancel := context.WithTimeout(bg, time.Second)
		defer cancel()
		begin = time.Now()
		answers = []error{rpc(420, "FLOOD_WAIT_50000")}
		if err := call(ctx, &tg.UpdatesGetStateRequest{}, nil); err == nil || time.Since(begin) > time.Second {
			t.Error(err, time.Since(begin))
		}
	})
}

func TestPace(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		method  string
		created time.Time
		want    time.Duration
	}{
		{"updates.getChannelDifference", now, 3 * time.Second},
		{"updates.getChannelDifference", now.Add(-2 * time.Hour), time.Second},
		{"updates.getDifference", now, 0},
		{"messages.getDialogs", now, 2 * time.Second},
		{"channels.getMessages", now, 300 * time.Millisecond},
	} {
		if got := pace(c.method, c.created); got != c.want {
			t.Errorf("%s: %v instead of %v", c.method, got, c.want)
		}
	}
}
