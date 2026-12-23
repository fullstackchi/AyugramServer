package recorder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"ayugram-server/store"
	"ayugram-server/wire"
)

const (
	partSize = 512 << 10
	// Two of three workers take only files up to this size and self-destructing
	// ones, so a huge file never blocks them.
	quickFile    = 10 << 20
	syncInterval = 32 << 20
	maxAttempts  = 10               // for a long message, and until the pauses stop growing
	maxRefusals  = 10               // if Telegram refuses, or sends something wrong
	maxFaults    = 36               // about a week of other failures
	fullInterval = 10 * time.Minute // until a file that does not fit is looked at again
)

// busyFiles stops two workers, also of different accounts, from fetching the
// same file.
type busyFiles struct {
	mu   sync.Mutex
	keys map[string]bool
}

func (b *busyFiles) take(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.keys[key] {
		return false
	}
	if b.keys == nil {
		b.keys = map[string]bool{}
	}
	b.keys[key] = true
	return true
}

func (b *busyFiles) release(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.keys, key)
}

type downloads struct {
	*account
	client *telegram.Client
	api    *tg.Client
	calls  *calls
}

func (d *downloads) run(ctx context.Context, maxSize int64) {
	for ctx.Err() == nil {
		found, err := d.one(ctx, maxSize)
		if err != nil && ctx.Err() == nil {
			d.log.Error("the download queue failed", "error", err)
			found = false
		}
		if found {
			continue
		}
		select {
		case <-ctx.Done():
		case <-d.wake:
		case <-time.After(2 * d.timing.tick):
		}
	}
}

// one downloads the most important waiting file. An error concerns the
// database, not the file.
func (d *downloads) one(ctx context.Context, maxSize int64) (found bool, err error) {
	list, err := d.Store.Sources(ctx, d.id, time.Now().Unix(), maxSize, 50)
	if err != nil {
		return false, err
	}
	full := 0
	defer func() {
		if full > 0 {
			d.log.Warn("some files do not fit on the disk and have to wait", "files", full)
		}
	}()
	for _, src := range list {
		if !d.busy.take(src.Media) {
			continue
		}
		defer d.busy.release(src.Media)
		if due, err := d.Store.Due(ctx, d.id, src.Media, time.Now().Unix()); err != nil {
			return false, err
		} else if !due { // another worker has finished or postponed it since
			continue
		}
		free, err := d.Store.FreeSpace()
		if err != nil {
			return false, err
		}
		if free < d.Limits.MinFree {
			d.log.Warn("the disk is almost full, files are not downloaded", "free bytes", free)
			return false, sleep(ctx, time.Minute)
		}
		if free-(src.Size-src.Done) < d.Limits.MinFree { // a smaller one may fit
			full++
			if err := d.Store.Update(ctx, func(t *store.Tx) error {
				return t.Postpone(d.id, src.Media, time.Now().Add(fullInterval).Unix(), src.Attempts, src.Refusals)
			}); err != nil {
				return false, err
			}
			continue
		}
		err = d.fetch(ctx, src)
		var gone goneError
		switch {
		case err == nil:
			return true, nil
		case ctx.Err() != nil:
			return false, nil
		case errors.As(err, &gone):
			return true, d.Store.Update(ctx, func(t *store.Tx) error { return t.DropSource(d.id, src, gone.reason) })
		case d.connected.Load() == 0: // not the fault of the file
			return false, nil
		}
		d.log.Warn("a download failed", "file", src.Media, "attempt", src.Attempts+src.Refusals+1, "error", err)
		return true, d.Store.Update(ctx, func(t *store.Tx) error {
			delay := min(d.timing.retry<<min(src.Attempts+src.Refusals, maxAttempts), 6*time.Hour)
			if refused(err) || errors.Is(err, errWrongSize) {
				src.Refusals++
			} else {
				src.Attempts++
			}
			if src.Refusals >= maxRefusals || src.Attempts >= maxFaults {
				return t.DropSources(d.id, src.Media, wire.ReasonFailed)
			}
			return t.Postpone(d.id, src.Media, time.Now().Add(delay).Unix(), src.Attempts, src.Refusals)
		})
	}
	return false, nil
}

var errWrongSize = errors.New("the file does not have the announced size")

// goneError means that this message no longer leads to the file.
type goneError struct{ reason string }

func (e goneError) Error() string { return "the message no longer has the file: " + e.reason }

// fetch streams the file to disk, continues an earlier part, and stores it.
func (d *downloads) fetch(ctx context.Context, src store.Source) (err error) {
	loc, err := tg.DecodeInputFileLocation(&bin.Buffer{Buf: src.Location})
	if err != nil {
		return err
	}
	// The announced size of a photo is only a hint. Its end is a short part.
	size := src.Size
	if _, ok := loc.(*tg.InputPhotoFileLocation); ok {
		size = 0
	}
	path := filepath.Join(d.Store.TempDir(), src.Media)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	// Bytes after the recorded length may be garbage after a power failure.
	done := src.Done - src.Done%partSize
	if st, err := f.Stat(); err != nil || st.Size() < done {
		done = 0
	}
	if err := f.Truncate(done); err != nil {
		return err
	}
	synced := done
	keep := func() error {
		if done == synced {
			return nil
		}
		if err := f.Sync(); err != nil {
			return err
		}
		synced = done
		return d.Store.Update(context.WithoutCancel(ctx), func(t *store.Tx) error { return t.SetDone(src.Media, done) })
	}
	complete := false
	defer func() {
		if !complete {
			err = errors.Join(err, keep())
		}
	}()

	for renewed := false; ; {
		if err := d.calls.wait(ctx, fileSetup, 0); err != nil {
			return err
		}
		inv, err := d.client.FileDC(ctx, src.DC)
		if err != nil {
			return err
		}
		res, err := tg.NewClient(inv).UploadGetFile(ctx, &tg.UploadGetFileRequest{Location: loc, Offset: done, Limit: partSize})
		if downloader.IsFileReferenceError(err) || tgerr.Is(err, "LOCATION_INVALID", "FILE_ID_INVALID") {
			if renewed { // the new location does not work either
				return err
			}
			if loc, src.DC, err = d.renew(ctx, src); err != nil {
				return err
			}
			renewed = true
			continue
		}
		if err != nil {
			return err
		}
		part, ok := res.(*tg.UploadFile)
		if !ok {
			return fmt.Errorf("unexpected answer %T", res)
		}
		renewed = false
		if _, err := f.WriteAt(part.Bytes, done); err != nil {
			return err
		}
		done += int64(len(part.Bytes))
		if len(part.Bytes) < partSize || done == size {
			break
		}
		if done > size && size > 0 || done > d.Limits.File {
			break // reported below
		}
		if done-synced >= syncInterval {
			if err := keep(); err != nil {
				return err
			}
		}
	}
	complete = true // from here on, only a whole new attempt helps
	if done == 0 || size > 0 && done != size || done > d.Limits.File {
		return errors.Join(fmt.Errorf("%w: %d bytes instead of %d", errWrongSize, done, src.Size),
			d.Store.Update(ctx, func(t *store.Tx) error { return t.SetDone(src.Media, 0) }))
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Also when the program is stopping. Otherwise everything is loaded again.
	_, err = d.Store.AddFile(context.WithoutCancel(ctx), path, src.Media)
	return err
}

// renew asks for the message again, because the right to download its file has
// run out.
func (d *downloads) renew(ctx context.Context, src store.Source) (tg.InputFileLocationClass, int, error) {
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: src.MsgID}}
	var res tg.MessagesMessagesClass
	var err error
	if src.Chat.Type == wire.Channel {
		var p store.Peer
		if p, err = d.Store.Peer(ctx, d.id, src.Chat); err != nil {
			return nil, 0, err
		}
		res, err = d.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: p.ID, AccessHash: p.AccessHash}, ID: ids,
		})
	} else {
		res, err = d.api.MessagesGetMessages(ctx, ids)
	}
	if tgerr.Is(err, "CHANNEL_PRIVATE", "CHANNEL_INVALID", "MESSAGE_IDS_EMPTY", "MSG_ID_INVALID") {
		return nil, 0, goneError{wire.ReasonFailed}
	}
	if err != nil {
		return nil, 0, err
	}
	m := pick(res, src.MsgID)
	if m == nil {
		return nil, 0, goneError{wire.ReasonExpired}
	}
	if shortened(m) { // the file may be in the rest
		if found, err := whole(ctx, d.Store, d.api, d.id, src.Chat, src.MsgID); err == nil && found != nil {
			m = found
		}
	}
	c := converter{
		self: d.id, limits: &d.Limits,
		peer:  func(p wire.Peer) (store.Peer, error) { return store.Peer{Peer: p}, nil },
		known: func(wire.Peer, int) (*wire.Message, error) { return nil, nil },
	}
	c.message(m)
	for _, s := range c.sources {
		if s.Media != src.Media {
			continue
		}
		if err := d.Store.Update(ctx, func(t *store.Tx) error { return t.AddSource(d.id, s) }); err != nil {
			return nil, 0, err
		}
		loc, err := tg.DecodeInputFileLocation(&bin.Buffer{Buf: s.Location})
		return loc, s.DC, err
	}
	return nil, 0, goneError{wire.ReasonExpired}
}
