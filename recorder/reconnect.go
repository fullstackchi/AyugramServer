package recorder

import (
	"time"

	"github.com/cenkalti/backoff/v4"
)

const (
	// After a connection that broke within steady, the next one is opened after
	// a pause that doubles up to maxReconnect.
	reconnectAfter = time.Second
	maxReconnect   = 30 * time.Second
	steady         = 30 * time.Second
	// Without internet, Telegram does not notice the attempts. They stay
	// frequent, so that little is missed when it is back.
	firstAttempt = 100 * time.Millisecond
	maxAttempt   = 5 * time.Second
)

// reconnection tells gotd when to open the next connection. By itself, gotd
// opens it at once after each one that was completed.
type reconnection struct {
	opened         time.Time // zero if the last attempt was not completed
	pause, attempt time.Duration
}

func newReconnection() backoff.BackOff { return &reconnection{} }

// Reset is called when a connection is completed.
func (r *reconnection) Reset() { r.opened = time.Now() }

func (r *reconnection) NextBackOff() time.Duration {
	if r.opened.IsZero() {
		r.attempt = min(max(2*r.attempt, firstAttempt), maxAttempt)
		return r.attempt
	}
	if time.Since(r.opened) >= steady {
		r.pause = 0
	}
	r.opened, r.attempt = time.Time{}, 0
	r.pause = min(max(2*r.pause, reconnectAfter), maxReconnect)
	return r.pause
}
