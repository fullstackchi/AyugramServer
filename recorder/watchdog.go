package recorder

import (
	"context"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	// silentLoop is how long gotd's main loop may show no sign of life. It
	// normally asks for the news after 15 quiet minutes at the latest.
	silentLoop = time.Hour
	// hanging is how long an attempt to connect may bring neither success nor
	// failure. gotd waits without a limit for the answer to its first request.
	// It is longer than callTimeout, which ends the check of the login.
	hanging = 3 * time.Minute
	// closing is how long a connection may take to end.
	closing = 2 * time.Minute
)

// watch ends a connection whose main loop hangs, or that is never completed,
// and account.run then opens a new one. It only looks at what happens anyway,
// and never asks Telegram. Without internet, every attempt fails soon, so that
// is not a reason.
//
// However the connection ends, the program ends if that takes too long.
//
// It must not use the database or a lock of the connection, because they may be
// the reason. ended is closed when the connection has ended.
func (a *account) watch(ctx context.Context, cancel func(), c *calls, ended <-chan struct{}) {
	tick := time.NewTicker(a.timing.tick)
	defer tick.Stop()
	last := time.Now()
	var seen, attempt int64
	var silent, waiting time.Duration
	for ctx.Err() == nil && silent < a.timing.silent && waiting < a.timing.hanging {
		select {
		case <-ctx.Done():
			continue
		case <-tick.C:
		}
		passed := step(&last, 2*a.timing.tick)
		if signs := c.signs.Load(); signs != seen {
			seen, silent = signs, 0
		} else if seen > 0 && a.connected.Load() != 0 {
			silent += passed
		}
		if n := a.attempts.Load(); n != attempt || a.connected.Load() != 0 {
			attempt, waiting = n, 0
		} else {
			waiting += passed
		}
	}
	switch {
	case ctx.Err() != nil:
	case waiting >= a.timing.hanging:
		a.log.Warn("Telegram does not complete the connection, a new one is opened", "waited", waiting)
		cancel()
	default:
		a.log.Error("the connection hangs and is opened again. Please report this together with the next lines", "no sign of life for", silent)
		a.logStacks()
		cancel()
	}
	select {
	case <-ended:
	case <-time.After(closing):
		// A second connection next to the first one could cost the login. So
		// only a new start of the program helps, and systemd or Docker does it.
		a.log.Error("the connection that hangs cannot be ended, so the program ends")
		a.logStacks()
		a.exit()
	}
}

// step returns how much time has passed since last, and at most limit. The rest
// was a sleeping computer, or a clock that was set.
func step(last *time.Time, limit time.Duration) time.Duration {
	now := time.Now()
	passed := min(now.Sub(*last), limit)
	*last = now
	return max(passed, 0)
}

var different = regexp.MustCompile(`goroutine \d+|0x[0-9a-f]+\??|, \d+ minutes`)

// logStacks writes what every goroutine is doing. Equal ones are counted, since
// each channel has its own. Stacks contain addresses, but no content.
func (a *account) logStacks() {
	b := make([]byte, 1<<20)
	n := runtime.Stack(b, true)
	for n == len(b) && n < 64<<20 {
		b = make([]byte, 2*len(b))
		n = runtime.Stack(b, true)
	}
	var order []string
	first, count := map[string]string{}, map[string]int{}
	for text := range strings.SplitSeq(string(b[:n]), "\n\n") {
		key := different.ReplaceAllString(text, "")
		if count[key]++; count[key] == 1 {
			order = append(order, key)
			first[key] = text
		}
	}
	for _, key := range order {
		a.log.Error("stack", "goroutines", count[key], "first", first[key])
	}
}
