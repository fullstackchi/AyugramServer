package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"ayugram-server/wire"
)

// maxWait is the connected time after which a missing file no longer holds up
// its event.
const maxWait = 6 * 60 * 60

// Save stores a new message or a new state of a known one. If text, entities
// or files changed, the old version is published.
//
// m.EditDate is the edit date from Telegram, and hidden its edit_hide flag. A
// file with an empty status is wanted; an unavailable one needs a reason. at is
// used as the time of a change for which Telegram gives no date.
func (t *Tx) Save(account int64, m wire.Message, hidden bool, at int64) error {
	edited := m.EditDate
	id, old, err := t.find(account, m.Chat, m.ID)
	if err == nil && old != nil && destroyed(old, &m) {
		if err = t.Destroy(account, channelID(m.Chat), m.ID, at); err == nil {
			id, old, err = t.find(account, m.Chat, m.ID)
		}
	}
	if err != nil {
		return err
	}
	if id == 0 {
		m.LastEditDate = edited
		if hidden {
			m.EditDate = 0
		}
		if err := t.wantFiles(&m, at); err != nil {
			return err
		}
		_, err = t.exec("INSERT INTO messages (account, chat_type, chat_id, msg_id, body) VALUES (?, ?, ?, ?, ?)",
			account, chatType(m.Chat.Type), m.Chat.ID, m.ID, encode(&m))
		return err
	}
	if old == nil { // already deleted
		return nil
	}
	if content(old) == content(&m) {
		m.EditDate, m.LastEditDate = old.EditDate, max(old.LastEditDate, edited)
		if m.Reply != nil && m.Reply.Text == "" && old.Reply != nil {
			m.Reply = old.Reply
		}
		if encode(old) == encode(&m) {
			return nil
		}
		return t.setBody(id, &m)
	}
	if edited < old.LastEditDate { // a repeated older state
		return nil
	}
	if m.Rich && old.Rich && edited == old.LastEditDate {
		// The same version. The full text of a long rich message has to be
		// fetched separately, and that can fail once and work later.
		if len(m.Text) <= len(old.Text) {
			return nil
		}
		m.EditDate, m.LastEditDate = old.EditDate, old.LastEditDate
		if err := t.wantFiles(&m, at); err != nil {
			return err
		}
		return t.setBody(id, &m)
	}
	if edited == 0 {
		edited = at
	}
	// First, so that the old version also waits for a file that was dropped and
	// is now fetched again.
	if err := t.wantFiles(&m, at); err != nil {
		return err
	}
	if err := t.addPending(account, id, wire.Edited, edited, old); err != nil {
		return err
	}
	m.EditDate, m.LastEditDate = edited, edited
	if err := t.setBody(id, &m); err != nil {
		return err
	}
	return t.flush(id)
}

// Missing tells whether a version of a message is not stored yet and newer than
// the stored one. A deleted message has no newer version. gone means that only
// the deletion is known, see DeleteGone.
func (t *Tx) Missing(account int64, chat wire.Peer, msgID int, edited int64) (missing, gone bool, err error) {
	id, m, err := t.find(account, chat, msgID)
	if err != nil || id != 0 {
		return m != nil && edited > m.LastEditDate, false, err
	}
	at, err := t.goneAt(account, chat, msgID)
	return true, at != 0, err
}

func (t *Tx) goneAt(account int64, chat wire.Peer, msgID int) (at int64, err error) {
	err = t.queryRow("SELECT at FROM gone WHERE account = ? AND channel = ? AND msg_id = ?", account, channelID(chat), msgID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return at, err
}

// DeleteGone publishes a message that was deleted before its content was known.
func (t *Tx) DeleteGone(account int64, chat wire.Peer, msgID int) error {
	at, err := t.goneAt(account, chat, msgID)
	if err != nil || at == 0 {
		return err
	}
	return t.Delete(account, channelID(chat), []int{msgID}, at)
}

// Delete publishes the last version of each known message, and notes the unknown
// ones. channel is 0 for private chats and small groups.
func (t *Tx) Delete(account, channel int64, ids []int, at int64) error {
	for _, msgID := range ids {
		id, m, err := t.find(account, boxPeer(channel), msgID)
		if err != nil {
			return err
		}
		if id == 0 {
			if _, err := t.exec("INSERT OR IGNORE INTO gone (account, channel, msg_id, at) VALUES (?, ?, ?, ?)", account, channel, msgID, at); err != nil {
				return err
			}
		}
		if m == nil {
			continue
		}
		if err := t.addPending(account, id, wire.Deleted, at, m); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE messages SET body = '', expires = 0 WHERE id = ?", id); err != nil {
			return err
		}
		if err := t.flush(id); err != nil {
			return err
		}
	}
	return nil
}

// Destroy handles self-destructing media that was opened: the version with the
// file is published, and the message goes on without it.
func (t *Tx) Destroy(account, channel int64, msgID int, at int64) error {
	id, m, err := t.find(account, boxPeer(channel), msgID)
	if err != nil || m == nil || m.Media == nil || m.Media.TTLSeconds == 0 || m.Media.ID == 0 {
		return err
	}
	at = max(at, m.LastEditDate)
	if err := t.addPending(account, id, wire.Edited, at, m); err != nil {
		return err
	}
	gone := *m
	gone.EditDate, gone.LastEditDate = at, at
	gone.Media = &wire.Media{Type: m.Media.Type, TTLSeconds: m.Media.TTLSeconds}
	if m.Media.File != nil {
		gone.Media.File = &wire.File{Status: wire.Unavailable, Reason: wire.ReasonExpired, MimeType: m.Media.File.MimeType}
	}
	if err := t.setBody(id, &gone); err != nil {
		return err
	}
	return t.flush(id)
}

// destroyed tells whether a new state of a message lost its self-destructing
// media.
func destroyed(old, m *wire.Message) bool {
	return old.Media != nil && old.Media.TTLSeconds != 0 && old.Media.ID != 0 &&
		m.Media != nil && m.Media.TTLSeconds != 0 && m.Media.ID == 0
}

// SetExpiry sets when the auto-delete timer of a message runs out. 0 means
// never.
func (t *Tx) SetExpiry(account int64, chat wire.Peer, msgID int, expires int64) error {
	id, m, err := t.find(account, chat, msgID)
	if err != nil || m == nil {
		return err
	}
	_, err = t.exec("UPDATE messages SET expires = ? WHERE id = ? AND expires <> ?", expires, id, expires)
	return err
}

// Expired is a message whose auto-delete timer ran out at the time At.
type Expired struct {
	Channel int64 // 0 for private chats and small groups
	ID      int
	At      int64
	row     int64
}

// Expired returns up to limit messages whose timer ran out, the oldest first,
// from the one that comes after the given one. There can be very many after a
// long absence, so a caller that cannot handle them all goes through them in
// parts.
func (s *Store) Expired(ctx context.Context, account, now int64, after Expired, limit int) ([]Expired, error) {
	// SQLite begins at the first of several lower limits. So the last row has to
	// come before "expires > 0", which the index needs.
	rows, err := s.r.QueryContext(ctx, `SELECT iif(chat_type = 2, chat_id, 0), msg_id, expires, id FROM messages
		WHERE account = ? AND (expires, id) > (?, ?) AND expires > 0 AND expires <= ? ORDER BY expires, id LIMIT ?`, account, after.At, after.row, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Expired
	for rows.Next() {
		var e Expired
		if err := rows.Scan(&e.Channel, &e.ID, &e.At, &e.row); err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// Expire publishes a message from Expired as deleted. News may have arrived
// since the list was read, and may have changed or removed the timer. Then
// nothing happens.
func (t *Tx) Expire(account int64, e Expired) error {
	var same bool
	if err := t.queryRow("SELECT EXISTS (SELECT 1 FROM messages WHERE id = ? AND expires = ?)", e.row, e.At).Scan(&same); err != nil || !same {
		return err
	}
	return t.Delete(account, e.Channel, []int{e.ID}, e.At)
}

// Current returns the stored content of a message, or nil.
func (t *Tx) Current(account int64, chat wire.Peer, msgID int) (*wire.Message, error) {
	_, m, err := t.find(account, chat, msgID)
	if m != nil && (m.Chat.Type != chat.Type || m.Chat.ID != chat.ID) {
		return nil, err
	}
	return m, err
}

func channelID(p wire.Peer) int64 {
	if p.Type == wire.Channel {
		return p.ID
	}
	return 0
}

func boxPeer(channel int64) wire.Peer {
	if channel != 0 {
		return wire.Peer{Type: wire.Channel, ID: channel}
	}
	return wire.Peer{Type: wire.User}
}

// find returns id 0 for an unknown message and a nil message for a deleted one.
func (t *Tx) find(account int64, chat wire.Peer, msgID int) (id int64, m *wire.Message, err error) {
	var row *sql.Row
	if chat.Type == wire.Channel {
		row = t.queryRow("SELECT id, body FROM messages WHERE account = ? AND chat_type = 2 AND chat_id = ? AND msg_id = ?", account, chat.ID, msgID)
	} else {
		row = t.queryRow("SELECT id, body FROM messages WHERE account = ? AND msg_id = ? AND chat_type < 2", account, msgID)
	}
	var body []byte
	if err = row.Scan(&id, &body); err != nil || len(body) == 0 {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return id, nil, err
	}
	m = new(wire.Message)
	return id, m, json.Unmarshal(body, m)
}

func (t *Tx) setBody(id int64, m *wire.Message) error {
	_, err := t.exec("UPDATE messages SET body = ? WHERE id = ?", encode(m), id)
	return err
}

func encode(m *wire.Message) string {
	b, err := json.Marshal(m)
	if err != nil { // only possible for NaN and infinity
		panic(err)
	}
	return string(b)
}

// content identifies a version: two states with the same content are not an
// edit.
func content(m *wire.Message) string {
	var files []string
	for _, f := range m.Files() {
		files = append(files, MediaKey(f))
	}
	b, _ := json.Marshal([]any{m.Text, append([]wire.Entity{}, m.Entities...), append([]string{}, files...)})
	return string(b)
}

// MediaKey names a Telegram file. It is empty for destroyed media.
func MediaKey(m *wire.Media) string {
	switch {
	case m.ID == 0:
		return ""
	case m.Type == "photo":
		return "p" + strconv.FormatInt(m.ID, 10)
	}
	return "d" + strconv.FormatInt(m.ID, 10)
}

func (t *Tx) wantFiles(m *wire.Message, at int64) error {
	for _, f := range m.Files() {
		key := MediaKey(f)
		if key == "" {
			continue
		}
		reason := "iif(sha256 = '', '', reason)" // wanted, also if it was given up before
		if f.File.Status == wire.Unavailable {
			reason = "reason"
		}
		if _, err := t.exec(`INSERT INTO media (key, reason, broadcast) VALUES (?, ?, ?)
			ON CONFLICT DO UPDATE SET broadcast = min(broadcast, excluded.broadcast), reason = `+reason, key, f.File.Reason, m.Post); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE files SET used = ? WHERE sha256 = (SELECT sha256 FROM media WHERE key = ?) AND used < ?", at, key, at); err != nil {
			return err
		}
	}
	return nil
}

// addPending puts an event into the queue. flush then publishes what is ready.
func (t *Tx) addPending(account, message int64, typ string, at int64, m *wire.Message) error {
	res, err := t.exec("INSERT INTO pending (account, message, type, at, body) VALUES (?, ?, ?, ?, ?)", account, message, typ, at, encode(m))
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for _, f := range m.Files() {
		key := MediaKey(f)
		if _, err := t.exec("INSERT OR IGNORE INTO pending_media (media, pending) SELECT key, ? FROM media WHERE key = ? AND sha256 = '' AND reason = ''", id, key); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE sources SET rank = 1 WHERE media = ? AND rank > 1", key); err != nil {
			return err
		}
		// The event may still wait for another file. This one must not be
		// dropped meanwhile.
		if _, err := t.exec("UPDATE files SET published = 1 WHERE sha256 = (SELECT sha256 FROM media WHERE key = ?)", key); err != nil {
			return err
		}
	}
	return nil
}

// flush publishes the events of a message in order, up to the first one that
// still waits for a file.
func (t *Tx) flush(message int64) error {
	for {
		var id, account, at int64
		var typ string
		var body []byte
		var waits bool
		err := t.queryRow(`SELECT id, account, type, at, body, EXISTS (SELECT 1 FROM pending_media WHERE pending = pending.id)
			FROM pending WHERE message = ? ORDER BY id LIMIT 1`, message).Scan(&id, &account, &typ, &at, &body, &waits)
		if errors.Is(err, sql.ErrNoRows) || err == nil && waits {
			return nil
		}
		if err != nil {
			return err
		}
		e := wire.Event{Type: typ, Message: new(wire.Message)}
		if typ == wire.Deleted {
			e.DeletedAt = at
		} else {
			e.ReplacedAt = at
		}
		if err := json.Unmarshal(body, e.Message); err != nil {
			return err
		}
		for _, f := range e.Message.Files() {
			if err := t.fillFile(f); err != nil {
				return err
			}
		}
		if err := t.publish(account, &e); err != nil {
			return err
		}
		if _, err := t.exec("DELETE FROM pending WHERE id = ?", id); err != nil {
			return err
		}
	}
}

func (t *Tx) fillFile(m *wire.Media) error {
	key := MediaKey(m)
	if key == "" {
		return nil
	}
	var sha, reason string
	var size sql.NullInt64
	err := t.queryRow("SELECT m.sha256, m.reason, f.size FROM media m LEFT JOIN files f USING (sha256) WHERE key = ?", key).Scan(&sha, &reason, &size)
	if err != nil {
		return fmt.Errorf("media of an event: %w", err)
	}
	if size.Valid {
		m.File.Status, m.File.Reason, m.File.SHA256, m.File.Size = wire.Available, "", sha, &size.Int64
		return nil
	}
	if reason == "" { // given up for this event, but meanwhile wanted again
		reason = wire.ReasonFailed
	}
	m.File.Status, m.File.Reason = wire.Unavailable, reason
	return nil
}

// MediaStored records in which stored file a Telegram file is.
func (t *Tx) MediaStored(key, sha string) error {
	return t.settle(key, sha, "")
}

func (t *Tx) MediaUnavailable(key, reason string) error {
	return t.settle(key, "", reason)
}

func (t *Tx) settle(key, sha, reason string) error {
	if _, err := t.exec("UPDATE media SET sha256 = ?, reason = ? WHERE key = ? AND sha256 = ''", sha, reason, key); err != nil {
		return err
	}
	if _, err := t.exec("UPDATE media SET done = 0 WHERE key = ?", key); err != nil {
		return err
	}
	if _, err := t.exec("DELETE FROM sources WHERE media = ?", key); err != nil {
		return err
	}
	messages, err := column[int64](t, "SELECT DISTINCT message FROM pending_media JOIN pending ON pending.id = pending WHERE media = ?", key)
	if err != nil {
		return err
	}
	if _, err := t.exec("DELETE FROM pending_media WHERE media = ?", key); err != nil {
		return err
	}
	if len(messages) > 0 {
		if _, err := t.exec("UPDATE files SET published = 1 WHERE sha256 = ?", sha); err != nil {
			return err
		}
	}
	for _, m := range messages {
		if err := t.flush(m); err != nil {
			return err
		}
	}
	return nil
}

// AddWait counts connected time for the account's waiting events, and publishes
// those whose files did not arrive within maxWait. The files are still wanted:
// their messages may exist for a long time.
func (s *Store) AddWait(ctx context.Context, account, seconds int64) error {
	var ops []func(*Tx) error
	err := s.Update(ctx, func(t *Tx) error {
		if _, err := t.exec("UPDATE pending SET waited = waited + ? WHERE account = ?", seconds, account); err != nil {
			return err
		}
		messages, err := column[int64](t, "SELECT DISTINCT message FROM pending WHERE account = ? AND waited >= ?", account, maxWait)
		for _, m := range messages {
			ops = append(ops, func(t *Tx) error {
				if _, err := t.exec("DELETE FROM pending_media WHERE pending IN (SELECT id FROM pending WHERE message = ? AND waited >= ?)", m, maxWait); err != nil {
					return err
				}
				return t.flush(m)
			})
		}
		return err
	})
	if err != nil {
		return err
	}
	return s.Batch(ctx, ops)
}

func column[T any](t *Tx, query string, args ...any) ([]T, error) {
	s, err := t.prepare(query)
	if err != nil {
		return nil, err
	}
	rows, err := s.Query(args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	return list, rows.Err()
}
