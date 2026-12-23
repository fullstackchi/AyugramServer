// Package store keeps messages, the event log and files in one data directory.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"ayugram-server/wire"
)

// migrations[n] turns version n of the database into version n+1.
var migrations = []string{`
CREATE TABLE accounts (
	user_id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	state TEXT NOT NULL,
	log_id TEXT NOT NULL,
	last_seq INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE devices (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	token_hash BLOB NOT NULL UNIQUE,
	created INTEGER NOT NULL
);
-- The current version of every message. An empty body means deleted.
CREATE TABLE messages (
	id INTEGER PRIMARY KEY,
	account INTEGER NOT NULL,
	chat_type INTEGER NOT NULL, -- 0 user, 1 group, 2 channel
	chat_id INTEGER NOT NULL,
	msg_id INTEGER NOT NULL,
	body TEXT NOT NULL,
	UNIQUE (account, chat_type, chat_id, msg_id)
);
-- Private chats and small groups share one id sequence per account, and
-- Telegram reports their deletions without a chat.
CREATE UNIQUE INDEX common_box ON messages (account, msg_id) WHERE chat_type < 2;
-- Events that wait for a file or for an earlier event of the same message.
CREATE TABLE pending (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	account INTEGER NOT NULL,
	message INTEGER NOT NULL,
	type TEXT NOT NULL,
	at INTEGER NOT NULL,
	body TEXT NOT NULL,
	waited INTEGER NOT NULL DEFAULT 0 -- seconds of connected time
);
CREATE INDEX pending_message ON pending (message);
CREATE TABLE pending_media (
	media TEXT NOT NULL,
	pending INTEGER NOT NULL,
	PRIMARY KEY (media, pending)
) WITHOUT ROWID;
CREATE INDEX pending_media_pending ON pending_media (pending);
-- One row per Telegram file. Without sha256 and reason it is still wanted.
CREATE TABLE media (
	key TEXT PRIMARY KEY,
	sha256 TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE files (
	sha256 TEXT PRIMARY KEY,
	size INTEGER NOT NULL,
	published INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE TABLE events (
	account INTEGER NOT NULL,
	seq INTEGER NOT NULL,
	event_id TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (account, seq)
);`, `
-- When the auto-delete timer of a message runs out. 0 means never.
ALTER TABLE messages ADD COLUMN expires INTEGER NOT NULL DEFAULT 0;
CREATE INDEX messages_expires ON messages (account, expires) WHERE expires > 0;
-- broadcast: seen only in broadcast channels. done: bytes of the unfinished
-- download that are safely on disk.
ALTER TABLE media ADD COLUMN broadcast INTEGER NOT NULL DEFAULT 0;
ALTER TABLE media ADD COLUMN done INTEGER NOT NULL DEFAULT 0;
CREATE INDEX media_sha256 ON media (sha256);
-- When a message with this file last arrived. published also covers files of
-- events that are still pending.
ALTER TABLE files ADD COLUMN used INTEGER NOT NULL DEFAULT 0;
-- The download queue: every message from which a wanted file can be fetched.
CREATE TABLE sources (
	media TEXT NOT NULL,
	account INTEGER NOT NULL,
	chat_type INTEGER NOT NULL,
	chat_id INTEGER NOT NULL,
	msg_id INTEGER NOT NULL,
	rank INTEGER NOT NULL, -- 0 self-destructing, 1 an event waits for it, 2 other
	size INTEGER NOT NULL,
	dc INTEGER NOT NULL,
	location BLOB NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	next INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (media, account, chat_type, chat_id, msg_id)
) WITHOUT ROWID;
CREATE INDEX sources_order ON sources (account, rank, size);
-- Secret. A new login gets a new id. Empty data means that the session ended.
CREATE TABLE sessions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	account INTEGER NOT NULL UNIQUE,
	api_id INTEGER NOT NULL,
	api_hash TEXT NOT NULL,
	data BLOB NOT NULL,
	created INTEGER NOT NULL,
	listed INTEGER NOT NULL DEFAULT 0 -- the channels were registered
);
CREATE TABLE update_state (
	account INTEGER PRIMARY KEY,
	pts INTEGER NOT NULL,
	qts INTEGER NOT NULL,
	date INTEGER NOT NULL,
	seq INTEGER NOT NULL
);
CREATE TABLE channel_state (
	account INTEGER NOT NULL,
	id INTEGER NOT NULL,
	pts INTEGER NOT NULL,
	PRIMARY KEY (account, id)
) WITHOUT ROWID;
CREATE TABLE peers (
	account INTEGER NOT NULL,
	chat_type INTEGER NOT NULL,
	id INTEGER NOT NULL,
	access_hash INTEGER NOT NULL, -- 0 is unknown
	name TEXT NOT NULL,
	username TEXT NOT NULL,
	forum INTEGER NOT NULL,
	bot INTEGER NOT NULL,
	PRIMARY KEY (account, chat_type, id)
) WITHOUT ROWID;`, `
-- Explains the state to the owner.
ALTER TABLE accounts ADD COLUMN note TEXT NOT NULL DEFAULT '';
-- The owner wants to end this login. Whoever holds the lock does it.
ALTER TABLE sessions ADD COLUMN logout INTEGER NOT NULL DEFAULT 0;
-- What the commands need to know about the service, and the other way round.
CREATE TABLE settings (
	name TEXT PRIMARY KEY,
	value TEXT NOT NULL
) WITHOUT ROWID;`, `
-- When Telegram was last asked about the channel. 0 means that Telegram has
-- reported a change since then.
ALTER TABLE channel_state ADD COLUMN asked INTEGER NOT NULL DEFAULT 0;
-- Until when Telegram forbids a call. Trying earlier makes the wait longer.
CREATE TABLE waits (
	account INTEGER NOT NULL,
	method TEXT NOT NULL,
	until INTEGER NOT NULL,
	PRIMARY KEY (account, method)
) WITHOUT ROWID;
-- Rich messages of which Telegram sent only the beginning.
CREATE TABLE shortened (
	account INTEGER NOT NULL,
	chat_type INTEGER NOT NULL,
	chat_id INTEGER NOT NULL,
	msg_id INTEGER NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	next INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account, chat_type, chat_id, msg_id)
) WITHOUT ROWID;`, `
-- The last sign of life of the service for this account.
ALTER TABLE accounts ADD COLUMN alive INTEGER NOT NULL DEFAULT 0;`, `
-- How long the wait was when it was stored, in seconds.
ALTER TABLE waits ADD COLUMN length INTEGER NOT NULL DEFAULT 86400;
ALTER TABLE sources ADD COLUMN refusals INTEGER NOT NULL DEFAULT 0;
-- The networks from which a valid token came, and when.
CREATE TABLE networks (
	network TEXT PRIMARY KEY,
	seen INTEGER NOT NULL
) WITHOUT ROWID;`, `
-- Messages that were deleted before their content was known.
CREATE TABLE gone (
	account INTEGER NOT NULL,
	channel INTEGER NOT NULL, -- 0 for private chats and small groups
	msg_id INTEGER NOT NULL,
	at INTEGER NOT NULL,
	PRIMARY KEY (account, channel, msg_id)
) WITHOUT ROWID;`, `
-- The files that belong to no event, for the regular clean-up.
CREATE INDEX files_loose ON files (used, size, published) WHERE NOT published;
-- The stories of the account itself.
CREATE TABLE stories (
	account INTEGER NOT NULL,
	id INTEGER NOT NULL,
	posted INTEGER NOT NULL,
	expires INTEGER NOT NULL,
	next INTEGER NOT NULL, -- when to read the viewers. 0 means never again
	viewers INTEGER NOT NULL DEFAULT 0, -- how many people were published
	events INTEGER NOT NULL DEFAULT 0, -- in how many events
	PRIMARY KEY (account, id)
) WITHOUT ROWID;
-- What was published about the viewers, to find what is new. Only for stories
-- that are read again.
CREATE TABLE story_viewers (
	account INTEGER NOT NULL,
	story INTEGER NOT NULL,
	user INTEGER NOT NULL,
	date INTEGER NOT NULL,
	reaction TEXT NOT NULL,
	PRIMARY KEY (account, story, user)
) WITHOUT ROWID;
-- When Telegram was last asked for the stories. 0 means that some may have been
-- missed for a long time.
ALTER TABLE accounts ADD COLUMN stories INTEGER NOT NULL DEFAULT 0;`}

var (
	ErrUnknownAccount = errors.New("unknown account")
	ErrUnknownFile    = errors.New("unknown file")
	ErrPosition       = errors.New("position does not belong to this log")
)

type Store struct {
	dir  string
	w, r *sql.DB // one writing connection, several reading ones

	files sync.Mutex // between the files on disk and their rows

	mu   sync.Mutex
	wake map[int64]chan struct{}
}

// FileName is the database in the data folder.
const FileName = "ayugram.db"

func Open(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{dir, filepath.Join(dir, "files"), filepath.Join(dir, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// SQLite gives its extra files the mode of the database file.
	path := filepath.Join(dir, FileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()

	dsn := "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath() +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	s := &Store{dir: dir, wake: map[int64]chan struct{}{}}
	if s.w, err = sql.Open("sqlite", dsn+"&_txlock=immediate"); err != nil {
		return nil, err
	}
	s.w.SetMaxOpenConns(1)
	if s.r, err = sql.Open("sqlite", dsn+"&_pragma=query_only(1)"); err != nil {
		s.w.Close()
		return nil, err
	}
	s.r.SetMaxOpenConns(8)
	err = s.migrate()
	// Another process may be creating or upgrading the database. SQLite itself
	// does not wait for one that switches a new database to WAL.
	for end := time.Now().Add(openWait); isBusy(err); err = s.migrate() {
		if time.Now().After(end) {
			err = errors.New("another program has been using it for a long time. Try again later")
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	return s, nil
}

const openWait = 2 * time.Minute

func isBusy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_BUSY
}

func (s *Store) migrate() error {
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var v int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("the data was written by a newer version (%d)", v)
	}
	for ; v < len(migrations); v++ {
		if _, err := tx.Exec(migrations[v] + fmt.Sprintf("PRAGMA user_version = %d;", v+1)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ErrInUse means that another process holds the lock.
var ErrInUse = errors.New("the data folder is in use by another ayugram-server")

// Lock makes this process the only one that may use the stored logins. A login
// used twice at the same time is destroyed by Telegram.
func (s *Store) Lock() (unlock func(), err error) {
	return lockFile(filepath.Join(s.dir, "lock"))
}

// Size returns how many bytes the database needs on disk.
func (s *Store) Size() (bytes int64, err error) {
	for _, name := range []string{FileName, FileName + "-wal"} {
		st, err := os.Stat(filepath.Join(s.dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		bytes += st.Size()
	}
	return bytes, nil
}

func (s *Store) Close() error { return errors.Join(s.r.Close(), s.w.Close()) }

// Tx is one write transaction.
type Tx struct {
	tx      *sql.Tx
	stmts   map[string]*sql.Stmt // clearing a chat repeats the same few statements thousands of times
	touched map[int64]bool       // accounts whose waiting readers must look again
}

func (t *Tx) prepare(query string) (*sql.Stmt, error) {
	if s := t.stmts[query]; s != nil {
		return s, nil
	}
	s, err := t.tx.Prepare(query) // closed with the transaction
	if err == nil {
		t.stmts[query] = s
	}
	return s, err
}

func (t *Tx) exec(query string, args ...any) (sql.Result, error) {
	s, err := t.prepare(query)
	if err != nil {
		return nil, err
	}
	return s.Exec(args...)
}

func (t *Tx) queryRow(query string, args ...any) *sql.Row {
	s, err := t.prepare(query)
	if err != nil {
		return t.tx.QueryRow(query, args...) // a Row that carries the error
	}
	return s.QueryRow(args...)
}

// Update runs fn in one transaction. Only one runs at a time, so sequence
// numbers become visible in ascending order.
func (s *Store) Update(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := &Tx{tx, map[string]*sql.Stmt{}, map[int64]bool{}}
	if err := fn(t); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for a := range t.touched {
		if ch := s.wake[a]; ch != nil {
			close(ch)
			delete(s.wake, a)
		}
	}
	return nil
}

// batch is how many small operations share one transaction. It keeps the only
// writing connection busy for well under a tenth of a second.
const batch = 100

// Batch runs operations in order, in several transactions. If it fails or the
// program dies, a part of them is done. The caller must then repeat all of
// them, so each one must tolerate that.
func (s *Store) Batch(ctx context.Context, ops []func(*Tx) error) error {
	for part := range slices.Chunk(ops, batch) {
		err := s.Update(ctx, func(t *Tx) error {
			for _, op := range part {
				if err := op(t); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Changed returns a channel that is closed at the next change of the log. Take
// it before reading the log, so that no change is missed.
func (s *Store) Changed(account int64) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake[account] == nil {
		s.wake[account] = make(chan struct{})
	}
	return s.wake[account]
}

const (
	StateOK            = "ok"
	StateConnecting    = "connecting"
	StateLoginRequired = "login_required"
	StateFrozen        = "frozen"
)

type Account struct {
	UserID  int64  `json:"user_id,string"`
	Name    string `json:"name"`
	State   string `json:"state"`
	LogID   string `json:"log_id"`
	LastSeq int64  `json:"last_seq"`
	Note    string `json:"-"` // explains the state to the owner
	Alive   int64  `json:"-"` // the last sign of life in Unix seconds, or 0
}

// PutAccount adds an account or changes its name and state. Its log stays.
func (t *Tx) PutAccount(userID int64, name, state string) error {
	_, err := t.exec(`INSERT INTO accounts (user_id, name, state, log_id) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET name = excluded.name, state = excluded.state, note = ''`,
		userID, name, state, randomID())
	return err
}

// SetState changes only the state. An unchanged one is not written.
func (t *Tx) SetState(userID int64, state, note string) error {
	_, err := t.exec("UPDATE accounts SET state = ?1, note = ?2 WHERE user_id = ?3 AND (state, note) <> (?1, ?2)", state, note, userID)
	return err
}

func (t *Tx) SetAlive(userID, at int64) error {
	_, err := t.exec("UPDATE accounts SET alive = ? WHERE user_id = ?", at, userID)
	return err
}

// RemoveAccount deletes the account with all its messages and events.
func (t *Tx) RemoveAccount(userID int64) error {
	t.touched[userID] = true
	for _, q := range []string{
		"DELETE FROM pending_media WHERE pending IN (SELECT id FROM pending WHERE account = ?)",
		"DELETE FROM pending WHERE account = ?",
		"DELETE FROM messages WHERE account = ?",
		"DELETE FROM events WHERE account = ?",
		"DELETE FROM sources WHERE account = ?",
		"DELETE FROM sessions WHERE account = ?",
		"DELETE FROM update_state WHERE account = ?",
		"DELETE FROM channel_state WHERE account = ?",
		"DELETE FROM waits WHERE account = ?",
		"DELETE FROM shortened WHERE account = ?",
		"DELETE FROM gone WHERE account = ?",
		"DELETE FROM stories WHERE account = ?",
		"DELETE FROM story_viewers WHERE account = ?",
		"DELETE FROM peers WHERE account = ?",
		"DELETE FROM accounts WHERE user_id = ?",
	} {
		if _, err := t.exec(q, userID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT user_id, name, state, log_id, last_seq, note, alive FROM accounts ORDER BY user_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Account{}
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.UserID, &a.Name, &a.State, &a.LogID, &a.LastSeq, &a.Note, &a.Alive); err != nil {
			return nil, err
		}
		list = append(list, a)
	}
	return list, rows.Err()
}

type Device struct {
	ID      int64
	Name    string
	Created time.Time
}

// AddDevice returns the token of the new device. Only its hash is stored.
func (t *Tx) AddDevice(name string) (token [32]byte, err error) {
	rand.Read(token[:])
	hash := sha256.Sum256(token[:])
	_, err = t.exec("INSERT INTO devices (name, token_hash, created) VALUES (?, ?, ?)", name, hash[:], time.Now().Unix())
	return token, err
}

func (t *Tx) RemoveDevice(id int64) (found bool, err error) {
	res, err := t.exec("DELETE FROM devices WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Networks returns from where a valid token came since then.
func (s *Store) Networks(ctx context.Context, since time.Time) (map[string]time.Time, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT network, seen FROM networks WHERE seen > ?", since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := map[string]time.Time{}
	for rows.Next() {
		var network string
		var seen int64
		if err := rows.Scan(&network, &seen); err != nil {
			return nil, err
		}
		list[network] = time.Unix(seen, 0)
	}
	return list, rows.Err()
}

// PutNetwork notes a network, and forgets those not seen since then.
func (t *Tx) PutNetwork(network string, seen, since time.Time) error {
	if _, err := t.exec("DELETE FROM networks WHERE seen <= ?", since.Unix()); err != nil {
		return err
	}
	_, err := t.exec("INSERT OR REPLACE INTO networks (network, seen) VALUES (?, ?)", network, seen.Unix())
	return err
}

// FindDevice looks for the hash of the token, so its timing tells nothing
// useful about the token itself.
func (s *Store) FindDevice(ctx context.Context, token [32]byte) (d Device, ok bool, err error) {
	hash := sha256.Sum256(token[:])
	err = s.r.QueryRowContext(ctx, "SELECT id, name FROM devices WHERE token_hash = ?", hash[:]).Scan(&d.ID, &d.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

func (s *Store) Devices(ctx context.Context) ([]Device, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT id, name, created FROM devices ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Device
	for rows.Next() {
		var d Device
		var created int64
		if err := rows.Scan(&d.ID, &d.Name, &created); err != nil {
			return nil, err
		}
		d.Created = time.Unix(created, 0)
		list = append(list, d)
	}
	return list, rows.Err()
}

// Setting returns an empty text if the setting is unknown.
func (s *Store) Setting(ctx context.Context, name string) (value string, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT value FROM settings WHERE name = ?", name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return value, err
}

func (t *Tx) PutSetting(name, value string) error {
	_, err := t.exec("INSERT OR REPLACE INTO settings (name, value) VALUES (?, ?)", name, value)
	return err
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func chatType(t string) int {
	switch t {
	case wire.User:
		return 0
	case wire.Group:
		return 1
	}
	return 2
}
