package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"ayugram-server/wire"
)

// Session is one login at Telegram. APIHash and Data are secret.
type Session struct {
	ID      int64 // a new login gets a new one
	Account int64
	APIID   int
	APIHash string
	Data    []byte
	Created time.Time
	Listed  bool // the channels were registered
	Logout  bool // the owner wants to end it
}

// ErrConnected means that the account has a working login.
var ErrConnected = errors.New("this account is already connected")

// PutSession stores a new login. It replaces one that has ended, but never a
// working one.
func (t *Tx) PutSession(s Session) error {
	if _, err := t.exec("DELETE FROM sessions WHERE account = ? AND length(data) = 0", s.Account); err != nil {
		return err
	}
	res, err := t.exec("INSERT INTO sessions (account, api_id, api_hash, data, created) VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING",
		s.Account, s.APIID, s.APIHash, s.Data, time.Now().Unix())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrConnected)
	}
	return nil
}

// LastAPI returns the API id and hash of the newest login, also if it has
// ended. The id is 0 if there was none.
func (s *Store) LastAPI(ctx context.Context) (id int, hash string, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT api_id, api_hash FROM sessions ORDER BY id DESC LIMIT 1").Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, hash, err
}

// Sessions returns the logins that have not ended.
func (s *Store) Sessions(ctx context.Context) ([]Session, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT id, account, api_id, api_hash, data, created, listed, logout FROM sessions WHERE length(data) > 0 ORDER BY account")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Session
	for rows.Next() {
		var v Session
		var created int64
		if err := rows.Scan(&v.ID, &v.Account, &v.APIID, &v.APIHash, &v.Data, &created, &v.Listed, &v.Logout); err != nil {
			return nil, err
		}
		v.Created = time.Unix(created, 0)
		list = append(list, v)
	}
	return list, rows.Err()
}

// SetSessionData changes the data of one login. It never touches a newer login
// of the same account.
func (t *Tx) SetSessionData(id int64, data []byte) error {
	_, err := t.exec("UPDATE sessions SET data = ? WHERE id = ? AND length(data) > 0", data, id)
	return err
}

// RequestLogout asks the holder of the lock to end the login of the account.
func (t *Tx) RequestLogout(account int64) (found bool, err error) {
	res, err := t.exec("UPDATE sessions SET logout = 1 WHERE account = ? AND length(data) > 0", account)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// EndSession forgets a login that no longer works. The data of the account
// stays. The note says what happened.
func (t *Tx) EndSession(id int64, note string) error {
	var account int64
	err := t.queryRow("UPDATE sessions SET data = x'' WHERE id = ? RETURNING account", id).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) { // replaced by a newer login
		return nil
	}
	if err != nil {
		return err
	}
	return t.SetState(account, StateLoginRequired, note)
}

func (t *Tx) SetListed(id int64) error {
	_, err := t.exec("UPDATE sessions SET listed = 1 WHERE id = ?", id)
	return err
}

// UpdateState is the position in the account's stream of updates.
type UpdateState struct{ Pts, Qts, Date, Seq int }

var errNoState = errors.New("the account has no update state")

func (s *Store) UpdateState(ctx context.Context, account int64) (v UpdateState, found bool, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT pts, qts, date, seq FROM update_state WHERE account = ?", account).Scan(&v.Pts, &v.Qts, &v.Date, &v.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	return v, err == nil, err
}

func (t *Tx) PutUpdateState(account int64, v UpdateState) error {
	_, err := t.exec("INSERT OR REPLACE INTO update_state (account, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)", account, v.Pts, v.Qts, v.Date, v.Seq)
	return err
}

// MoveUpdateState changes the given parts of an existing state.
func (t *Tx) MoveUpdateState(account int64, pts, qts, date, seq *int) error {
	res, err := t.exec(`UPDATE update_state SET pts = ifnull(?, pts), qts = ifnull(?, qts), date = ifnull(?, date), seq = ifnull(?, seq)
		WHERE account = ?`, pts, qts, date, seq, account)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(errNoState, err)
	}
	return nil
}

// Channel is a followed channel. Asked is when Telegram was last asked about
// it, in Unix seconds, or 0 if it has reported a change since then.
type Channel struct {
	ID    int64
	Pts   int
	Asked int64
}

// Channels returns the followed channels, the longest not asked about first.
func (s *Store) Channels(ctx context.Context, account int64) ([]Channel, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT id, pts, asked FROM channel_state WHERE account = ? ORDER BY asked, id", account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Channel
	for rows.Next() {
		var c Channel
		if err := rows.Scan(&c.ID, &c.Pts, &c.Asked); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) OneChannelPts(ctx context.Context, account, channel int64) (pts int, found bool, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT pts FROM channel_state WHERE account = ? AND id = ?", account, channel).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return pts, err == nil, err
}

func (t *Tx) PutChannelPts(account, channel int64, pts int) error {
	_, err := t.exec("INSERT INTO channel_state (account, id, pts) VALUES (?, ?, ?) ON CONFLICT DO UPDATE SET pts = excluded.pts", account, channel, pts)
	return err
}

// AddChannel starts to follow a channel at pts, which Telegram has just told,
// unless it is followed already.
func (t *Tx) AddChannel(account, channel int64, pts int, now int64) error {
	_, err := t.exec("INSERT OR IGNORE INTO channel_state (account, id, pts, asked) VALUES (?, ?, ?, ?)", account, channel, pts, now)
	return err
}

// SetAsked notes when Telegram was asked about a channel, or with 0 that it has
// to be asked.
func (t *Tx) SetAsked(account, channel, now int64) error {
	_, err := t.exec("UPDATE channel_state SET asked = ? WHERE account = ? AND id = ?", now, account, channel)
	return err
}

// PutWait notes until when Telegram forbids a call.
func (t *Tx) PutWait(account int64, method string, until time.Time) error {
	length := int64(time.Until(until)/time.Second) + 1
	_, err := t.exec("INSERT OR REPLACE INTO waits (account, method, until, length) VALUES (?, ?, ?, ?)", account, method, until.Unix()+1, length)
	return err
}

// Waits returns until when Telegram forbids calls, by method. The clock may have
// been wrong when a wait was stored, so none is longer than it was then.
func (s *Store) Waits(ctx context.Context, account int64) (map[string]time.Time, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT method, until, length FROM waits WHERE account = ?", account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := map[string]time.Time{}
	for rows.Next() {
		var method string
		var until, length int64
		if err := rows.Scan(&method, &until, &length); err != nil {
			return nil, err
		}
		now := time.Now()
		list[method] = now.Add(min(time.Unix(until, 0).Sub(now), time.Duration(length)*time.Second))
	}
	return list, rows.Err()
}

// Shortened is a message of which only the beginning is stored.
type Shortened struct {
	Chat     wire.Peer
	ID       int
	Attempts int
}

func (t *Tx) AddShortened(account int64, chat wire.Peer, id int) error {
	_, err := t.exec("INSERT OR REPLACE INTO shortened (account, chat_type, chat_id, msg_id) VALUES (?, ?, ?, ?)", account, chatType(chat.Type), chat.ID, id)
	return err
}

// NextShortened returns nil if none is due.
func (s *Store) NextShortened(ctx context.Context, account, now int64) (*Shortened, error) {
	var v Shortened
	var typ int
	err := s.r.QueryRowContext(ctx, "SELECT chat_type, chat_id, msg_id, attempts FROM shortened WHERE account = ? AND next <= ? ORDER BY next LIMIT 1", account, now).
		Scan(&typ, &v.Chat.ID, &v.ID, &v.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	v.Chat.Type = [...]string{wire.User, wire.Group, wire.Channel}[typ]
	return &v, err
}

func (t *Tx) PostponeShortened(account int64, v Shortened, until int64) error {
	_, err := t.exec("UPDATE shortened SET attempts = attempts + 1, next = ? WHERE account = ? AND chat_type = ? AND chat_id = ? AND msg_id = ?",
		until, account, chatType(v.Chat.Type), v.Chat.ID, v.ID)
	return err
}

func (t *Tx) DropShortened(account int64, v Shortened) error {
	_, err := t.exec("DELETE FROM shortened WHERE account = ? AND chat_type = ? AND chat_id = ? AND msg_id = ?", account, chatType(v.Chat.Type), v.Chat.ID, v.ID)
	return err
}

// Peer is what is known about a user or chat. An AccessHash of 0 is unknown.
type Peer struct {
	wire.Peer
	AccessHash int64
	Forum      bool
}

// PutPeer never replaces something known by something unknown.
func (t *Tx) PutPeer(account int64, p Peer) error {
	_, err := t.exec(`INSERT INTO peers (account, chat_type, id, access_hash, name, username, forum, bot) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
		ON CONFLICT DO UPDATE SET
			access_hash = iif(?4 = 0, access_hash, ?4),
			name = iif(?5 = '', name, ?5),
			username = iif(?5 = '', username, ?6),
			forum = iif(?5 = '', forum, ?7),
			bot = iif(?5 = '', bot, ?8)
		WHERE ?4 NOT IN (0, access_hash) OR ?5 <> '' AND (name, username, forum, bot) <> (?5, ?6, ?7, ?8)`,
		account, chatType(p.Type), p.ID, p.AccessHash, p.Name, p.Username, p.Forum, p.Bot)
	return err
}

const selectPeer = "SELECT access_hash, name, username, forum, bot FROM peers WHERE account = ? AND chat_type = ? AND id = ?"

func scanPeer(row *sql.Row, p wire.Peer) (Peer, error) {
	v := Peer{Peer: p}
	err := row.Scan(&v.AccessHash, &v.Name, &v.Username, &v.Forum, &v.Bot)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

// Peer fills in what is known. An unknown peer is not an error.
func (t *Tx) Peer(account int64, p wire.Peer) (Peer, error) {
	return scanPeer(t.queryRow(selectPeer, account, chatType(p.Type), p.ID), p)
}

func (s *Store) Peer(ctx context.Context, account int64, p wire.Peer) (Peer, error) {
	return scanPeer(s.r.QueryRowContext(ctx, selectPeer, account, chatType(p.Type), p.ID), p)
}

// Source is a message from which a wanted file can be downloaded.
type Source struct {
	Media    string // MediaKey
	Chat     wire.Peer
	MsgID    int
	Urgent   bool // self-destructing
	Size     int64
	DC       int
	Location []byte

	Attempts int   // that failed because of the network or of Telegram
	Refusals int   // Telegram refused, or sent something wrong
	Done     int64 // bytes that are already on disk
}

// AddSource queues a download, or updates the location of a queued one. It
// does nothing if the file is not wanted.
func (t *Tx) AddSource(account int64, v Source) error {
	rank := 2
	if v.Urgent {
		rank = 0
	}
	_, err := t.exec(`INSERT INTO sources (media, account, chat_type, chat_id, msg_id, rank, size, dc, location)
		SELECT key, ?2, ?3, ?4, ?5,
			iif(?6 > 0 AND EXISTS (SELECT 1 FROM pending_media WHERE media = key), 1, ?6), ?7, ?8, ?9
		FROM media WHERE key = ?1 AND sha256 = '' AND reason = ''
		ON CONFLICT DO UPDATE SET size = excluded.size, dc = excluded.dc, location = excluded.location,
			next = iif(location = excluded.location, next, 0)`,
		v.Media, account, chatType(v.Chat.Type), v.Chat.ID, v.MsgID, rank, v.Size, v.DC, v.Location)
	return err
}

// Sources returns downloads that are due, the most important first. Only
// self-destructing files may be larger than maxSize.
func (s *Store) Sources(ctx context.Context, account, now, maxSize int64, limit int) ([]Source, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT media, chat_type, chat_id, msg_id, rank = 0, size, dc, location, attempts, refusals, done
		FROM sources JOIN media ON key = media
		WHERE account = ? AND next <= ? AND (rank = 0 OR size <= ?) ORDER BY rank, size LIMIT ?`, account, now, maxSize, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Source
	for rows.Next() {
		var v Source
		var typ int
		if err := rows.Scan(&v.Media, &typ, &v.Chat.ID, &v.MsgID, &v.Urgent, &v.Size, &v.DC, &v.Location, &v.Attempts, &v.Refusals, &v.Done); err != nil {
			return nil, err
		}
		v.Chat.Type = [...]string{wire.User, wire.Group, wire.Channel}[typ]
		list = append(list, v)
	}
	return list, rows.Err()
}

// Due tells whether a download that Sources has returned is still wanted.
func (s *Store) Due(ctx context.Context, account int64, media string, now int64) (due bool, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sources WHERE media = ? AND account = ? AND next <= ?)", media, account, now).Scan(&due)
	return due, err
}

// SetDone records how much of an unfinished download is safely on disk.
func (t *Tx) SetDone(media string, bytes int64) error {
	_, err := t.exec("UPDATE media SET done = ? WHERE key = ?", bytes, media)
	return err
}

// Postpone delays the download of a file over this account, after so many
// failed attempts and refusals.
func (t *Tx) Postpone(account int64, media string, until int64, attempts, refusals int) error {
	_, err := t.exec("UPDATE sources SET attempts = ?, refusals = ?, next = ? WHERE media = ? AND account = ?", attempts, refusals, until, media, account)
	return err
}

// DropSource removes one message as a source. Without another source, the file
// is unavailable for this reason.
func (t *Tx) DropSource(account int64, v Source, reason string) error {
	if _, err := t.exec("DELETE FROM sources WHERE media = ? AND account = ? AND chat_type = ? AND chat_id = ? AND msg_id = ?",
		v.Media, account, chatType(v.Chat.Type), v.Chat.ID, v.MsgID); err != nil {
		return err
	}
	return t.giveUp(v.Media, reason)
}

// DropSources removes all messages of the account as sources of a file.
func (t *Tx) DropSources(account int64, media, reason string) error {
	if _, err := t.exec("DELETE FROM sources WHERE media = ? AND account = ?", media, account); err != nil {
		return err
	}
	return t.giveUp(media, reason)
}

func (t *Tx) giveUp(media, reason string) error {
	var left int
	if err := t.queryRow("SELECT count(*) FROM sources WHERE media = ?", media).Scan(&left); err != nil || left > 0 {
		return err
	}
	return t.MediaUnavailable(media, reason)
}

// Waiting returns how many files of the account wait for their download, and
// their size together.
func (s *Store) Waiting(ctx context.Context, account int64) (files int, bytes int64, err error) {
	err = s.r.QueryRowContext(ctx, `SELECT count(*), ifnull(sum(size), 0) FROM
		(SELECT max(size) AS size FROM sources WHERE account = ? GROUP BY media)`, account).Scan(&files, &bytes)
	return files, bytes, err
}
