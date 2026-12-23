// Package recorder follows Telegram accounts and stores what they receive.
package recorder

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/gotd/td/telegram"

	"ayugram-server/store"
)

type Limits struct {
	File          int64         // larger files are not saved
	BroadcastFile int64         // the same for broadcast channels
	Keep          time.Duration // how long files of messages without an event stay
	Budget        int64         // total size of these files
	LargeFile     int64         // larger ones are dropped first when over budget
	MinFree       int64         // free disk space at which downloads stop
}

func DefaultLimits() Limits {
	return Limits{File: 2 << 30, BroadcastFile: 50 << 20, Keep: 30 * 24 * time.Hour, Budget: 20 << 30, LargeFile: 50 << 20, MinFree: 2 << 30}
}

// LowSpace is the free disk space below which the owner is warned. Downloads
// stop at half of it, but the messages still need space.
func LowSpace(l Limits) int64 { return max(2*l.MinFree, 1<<30) }

const (
	sessionInterval = 2 * time.Second // how soon a new login or a logout is noticed
	cleanInterval   = 10 * time.Minute
	quietChannel    = 6 * time.Hour
)

type Service struct {
	Store  *store.Store
	Log    *slog.Logger
	Limits Limits
	// Telegram says how to connect. Everything else in it is set here. The zero
	// value is the real Telegram.
	Telegram telegram.Options
	Version  string

	timing timing
	exit   func() // ends the program at once
	busy   busyFiles

	mu     sync.Mutex
	pacers map[int64]*pacer // by account
}

// timing is changed only by tests.
type timing struct {
	pace    func(method string, created time.Time) time.Duration
	tick    time.Duration // between two looks at the timers
	restart time.Duration // first delay after a failure
	retry   time.Duration // first delay of a failed download
	quiet   time.Duration // a quiet channel is asked about again after this time
	silent  time.Duration // the watchdog acts after this time without a sign of life
	hanging time.Duration // and after this time with an attempt to connect that does not end
	recheck time.Duration // between two questions whether the account is frozen
}

// Run follows every account with a login until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	if s.timing.pace == nil {
		s.timing = timing{pace, time.Second, 5 * time.Second, time.Minute, quietChannel, silentLoop, hanging, time.Hour}
	}
	if s.exit == nil {
		s.exit = func() { os.Exit(1) }
	}
	if err := s.Store.SweepParts(ctx); err != nil {
		return err
	}
	type running struct {
		session int64
		logout  bool
		stop    context.CancelFunc
		done    chan struct{}
	}
	accounts := map[int64]running{}
	var all sync.WaitGroup
	defer all.Wait()
	ctx, cancel := context.WithCancel(ctx)
	all.Go(func() {
		if err := s.Store.Sweep(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("looking for lost files failed", "error", err)
		}
	})
	defer cancel()

	tick := time.NewTicker(min(sessionInterval, s.timing.tick*2))
	defer tick.Stop()
	var cleaned, warned time.Time
	for {
		if err := s.look(ctx, func(sessions map[int64]store.Session) {
			for id, r := range accounts {
				if v := sessions[id]; v.ID != r.session || v.Logout != r.logout { // ended, replaced, or to be ended
					r.stop()
					<-r.done // one login must never have two connections
					delete(accounts, id)
				}
			}
			for id, v := range sessions {
				if _, ok := accounts[id]; ok {
					continue
				}
				run, stop := context.WithCancel(ctx)
				r := running{v.ID, v.Logout, stop, make(chan struct{})}
				accounts[id] = r
				all.Go(func() {
					defer close(r.done)
					defer stop()
					newAccount(s, v).run(run)
				})
			}
		}); err != nil && ctx.Err() == nil {
			s.Log.Error("reading the accounts failed", "error", err)
		}
		if time.Since(cleaned) > cleanInterval {
			cleaned = time.Now()
			err := s.Store.Clean(ctx, cleaned.Add(-s.Limits.Keep).Unix(), s.Limits.Budget, s.Limits.LargeFile)
			if err != nil && ctx.Err() == nil {
				s.Log.Error("dropping old files failed", "error", err)
			}
			free, err := s.Store.FreeSpace()
			if err != nil {
				s.Log.Error("reading the free disk space failed", "error", err)
			} else if free < LowSpace(s.Limits) && time.Since(warned) > 24*time.Hour {
				warned = time.Now()
				s.Log.Warn("the disk is getting full. When it is full, no message can be saved any more", "free bytes", free)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// look passes on the current logins, and runs the timers of accounts without
// one.
func (s *Service) look(ctx context.Context, sessions func(map[int64]store.Session)) error {
	list, err := s.Store.Sessions(ctx)
	if err != nil {
		return err
	}
	byAccount := map[int64]store.Session{}
	for _, v := range list {
		byAccount[v.Account] = v
	}
	sessions(byAccount)
	accounts, err := s.Store.Accounts(ctx)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if _, ok := byAccount[a.UserID]; !ok && a.State == store.StateLoginRequired {
			// Telegram can tell nothing more about these messages.
			list, e := s.Store.Expired(ctx, a.UserID, time.Now().Unix(), store.Expired{}, expireBatch)
			err = errors.Join(err, e, s.expire(ctx, a.UserID, list))
		}
	}
	return err
}

// expireBatch is how many messages with an ended timer are looked at in one tick.
const expireBatch = 1000

// expire publishes messages whose auto-delete timer ran out. Telegram may not
// report them, so every client has to do this itself.
func (s *Service) expire(ctx context.Context, account int64, list []store.Expired) error {
	ops := make([]func(*store.Tx) error, len(list))
	for i, e := range list {
		ops[i] = func(t *store.Tx) error { return t.Expire(account, e) }
	}
	return s.Store.Batch(ctx, ops)
}
