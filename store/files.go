package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"ayugram-server/wire"
)

// TempDir is on the same disk as the files. Downloads are written there.
func (s *Store) TempDir() string { return filepath.Join(s.dir, "tmp") }

func (s *Store) filePath(sha string) string {
	return filepath.Join(s.dir, "files", sha[:2], sha[2:])
}

// AddFile moves a finished temporary file into the store and returns its hash.
// The file is complete on disk before the database mentions it. media are the
// keys of the Telegram files with this content. They become available in the
// same step, so that Clean cannot drop a file for which an event waits.
func (s *Store) AddFile(ctx context.Context, path string, media ...string) (sha string, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	s.files.Lock()
	defer s.files.Unlock()
	target := s.filePath(sha)
	if st, err := os.Stat(target); err == nil && st.Size() == size {
		if err := os.Remove(path); err != nil {
			return "", err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return "", err
		}
		if err := os.Rename(path, target); err != nil {
			return "", err
		}
		if err := errors.Join(syncDir(filepath.Dir(target)), syncDir(filepath.Join(s.dir, "files"))); err != nil {
			return "", err
		}
	}
	return sha, s.Update(ctx, func(t *Tx) error {
		_, err := t.exec("INSERT INTO files (sha256, size, used) VALUES (?, ?, ?) ON CONFLICT DO NOTHING", sha, size, time.Now().Unix())
		for _, key := range media {
			err = errors.Join(err, t.MediaStored(key, sha))
		}
		return err
	})
}

// Clean drops files that belong to no event: those not used since oldest, and
// then as many as needed until the rest fits into budget. Files that came only
// from broadcast channels go first, then other files above large, then
// everything else, each time the oldest first.
func (s *Store) Clean(ctx context.Context, oldest, budget, large int64) error {
	_, err := s.dropOldest(ctx, math.MaxInt64, "SELECT sha256, size FROM files WHERE NOT published AND used < ? ORDER BY used", oldest)
	if err != nil {
		return err
	}
	var excess int64
	if err := s.r.QueryRowContext(ctx, "SELECT ifnull(sum(size), 0) - ? FROM files WHERE NOT published", budget).Scan(&excess); err != nil {
		return err
	}
	for _, class := range []struct {
		query string
		size  int64
	}{
		{`SELECT sha256, size FROM files WHERE NOT published AND size > ?
			AND NOT EXISTS (SELECT 1 FROM media WHERE media.sha256 = files.sha256 AND NOT broadcast) ORDER BY used`, -1},
		{"SELECT sha256, size FROM files WHERE NOT published AND size > ? ORDER BY used", large},
		{"SELECT sha256, size FROM files WHERE NOT published AND size > ? ORDER BY used", -1},
	} {
		if excess, err = s.dropOldest(ctx, excess, class.query, class.size); err != nil {
			return err
		}
	}
	return nil
}

// dropOldest drops files in the order of the query until excess bytes are gone,
// and returns how many are left to drop.
func (s *Store) dropOldest(ctx context.Context, excess int64, query string, arg int64) (left int64, err error) {
	if excess <= 0 {
		return excess, nil
	}
	rows, err := s.r.QueryContext(ctx, query, arg)
	if err != nil {
		return excess, err
	}
	defer rows.Close()
	var drop []string
	for excess > 0 && rows.Next() {
		var sha string
		var size int64
		if err := rows.Scan(&sha, &size); err != nil {
			return excess, err
		}
		drop = append(drop, sha)
		excess -= size
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return excess, err
	}
	for part := range slices.Chunk(drop, batch) {
		if err := s.dropFiles(ctx, part); err != nil {
			return excess, err
		}
	}
	return excess, nil
}

// dropFiles first forgets the files and then removes them. A crash in between
// leaves files that Sweep finds.
func (s *Store) dropFiles(ctx context.Context, shas []string) error {
	s.files.Lock()
	defer s.files.Unlock()
	var gone []string
	err := s.Update(ctx, func(t *Tx) error {
		for _, sha := range shas {
			res, err := t.exec("DELETE FROM files WHERE sha256 = ? AND NOT published", sha)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 { // published meanwhile
				if err != nil {
					return err
				}
				continue
			}
			if _, err := t.exec("UPDATE media SET sha256 = '', reason = ? WHERE sha256 = ?", wire.ReasonNotKept, sha); err != nil {
				return err
			}
			gone = append(gone, sha)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, sha := range gone {
		err = errors.Join(err, os.Remove(s.filePath(sha)))
	}
	return err
}

// SweepParts removes the parts of downloads that no longer continue. It must run
// before downloads start.
func (s *Store) SweepParts(ctx context.Context) error {
	parts, err := os.ReadDir(s.TempDir())
	if err != nil {
		return err
	}
	for _, p := range parts {
		var n int
		err := s.r.QueryRowContext(ctx, "SELECT count(*) FROM media WHERE key = ? AND done > 0", p.Name()).Scan(&n)
		if err == nil && n == 0 {
			err = os.Remove(filepath.Join(s.TempDir(), p.Name()))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Sweep removes what a crash left on disk: files without a row. It looks at
// every file, which can take minutes, and nothing else waits for it.
func (s *Store) Sweep(ctx context.Context) error {
	root := filepath.Join(s.dir, "files")
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		sha := filepath.Base(filepath.Dir(path)) + d.Name()
		s.files.Lock()
		defer s.files.Unlock()
		var n int
		if err := s.r.QueryRowContext(ctx, "SELECT count(*) FROM files WHERE sha256 = ?", sha).Scan(&n); err != nil || n > 0 {
			return err
		}
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil // Clean was faster
	})
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" { // directories cannot be synced there
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// OpenFile opens a file that belongs to a published event.
func (s *Store) OpenFile(ctx context.Context, sha string) (*os.File, int64, error) {
	var size int64
	err := s.r.QueryRowContext(ctx, "SELECT size FROM files WHERE sha256 = ? AND published = 1", sha).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrUnknownFile
	}
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(s.filePath(sha))
	if err != nil {
		return nil, 0, errors.Join(ErrUnknownFile, err)
	}
	if st, err := f.Stat(); err != nil || st.Size() != size {
		f.Close()
		return nil, 0, errors.Join(ErrUnknownFile, errors.New("stored file has the wrong size"), err)
	}
	return f, size, nil
}

// Files returns the number and size of all stored files. kept is the part that
// belongs to events and is never dropped.
func (s *Store) Files(ctx context.Context) (files int, bytes, kept int64, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT count(*), ifnull(sum(size), 0), ifnull(sum(size) FILTER (WHERE published), 0) FROM files").Scan(&files, &bytes, &kept)
	return files, bytes, kept, err
}
