package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"ayugram-server/wire"
)

const (
	maxEvent = 1 << 20 // from the protocol
	// The protocol allows 8 MiB. Smaller pages keep the memory use low when
	// many requests are open. A page ends with the event that passes the limit.
	pageSize = 1 << 20
)

func (t *Tx) publish(account int64, e *wire.Event) error {
	seq, err := t.nextSeq(account)
	if err != nil {
		return err
	}
	e.Seq, e.EventID = seq, randomID()
	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(payload) > maxEvent {
		payload = shrink(e)
	}
	return t.insertEvent(account, seq, e.EventID, payload, e.Message)
}

// shrink makes an extreme rich message fit: first without previews, then
// without formatting, then with less text.
func shrink(e *wire.Event) []byte {
	m := *e.Message
	for _, f := range m.Files() {
		f.Preview = nil
	}
	e.Message = &m
	for {
		payload, _ := json.Marshal(e)
		switch {
		case len(payload) <= maxEvent:
			return payload
		case m.Entities != nil:
			m.Entities = nil
		case m.Text != "":
			m.Text = wire.CutText(m.Text, len(m.Text)/4)
		default: // cannot happen: Telegram limits every other field
			return payload
		}
	}
}

func (t *Tx) nextSeq(account int64) (seq int64, err error) {
	err = t.queryRow("UPDATE accounts SET last_seq = last_seq + 1 WHERE user_id = ? RETURNING last_seq", account).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrUnknownAccount
	}
	return seq, err
}

func (t *Tx) insertEvent(account, seq int64, id string, payload []byte, m *wire.Message) error {
	if _, err := t.exec("INSERT INTO events (account, seq, event_id, payload) VALUES (?, ?, ?, ?)", account, seq, id, payload); err != nil {
		return err
	}
	t.touched[account] = true
	if m == nil {
		return nil
	}
	for _, f := range m.Files() {
		if f.File.SHA256 == "" {
			continue
		}
		if _, err := t.exec("UPDATE files SET published = 1 WHERE sha256 = ?", f.File.SHA256); err != nil {
			return err
		}
	}
	return nil
}

// PublishRaw publishes a ready-made event with a new number and id. The
// development server uses it for fixtures, also for types unknown to us.
func (t *Tx) PublishRaw(account int64, raw []byte) error {
	var fields map[string]json.RawMessage
	var e wire.Event
	if err := errors.Join(json.Unmarshal(raw, &fields), json.Unmarshal(raw, &e)); err != nil {
		return err
	}
	seq, err := t.nextSeq(account)
	if err != nil {
		return err
	}
	id := randomID()
	fields["seq"], _ = json.Marshal(seq)
	fields["event_id"], _ = json.Marshal(id)
	payload, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return t.insertEvent(account, seq, id, payload, e.Message)
}

type Page struct {
	LogID   string            `json:"log_id"`
	LastSeq int64             `json:"last_seq"`
	Events  []json.RawMessage `json:"events"`
}

// Events returns what came after the position. With ErrPosition, LogID is set.
func (s *Store) Events(ctx context.Context, account int64, logID string, after int64, afterID string, limit int) (p Page, err error) {
	tx, err := s.r.BeginTx(ctx, nil) // one consistent view
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	err = tx.QueryRow("SELECT log_id, last_seq FROM accounts WHERE user_id = ?", account).Scan(&p.LogID, &p.LastSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrUnknownAccount
	}
	if err != nil {
		return p, err
	}
	if logID != p.LogID || after > p.LastSeq {
		return p, ErrPosition
	}
	if after > 0 {
		var id string
		err := tx.QueryRow("SELECT event_id FROM events WHERE account = ? AND seq = ?", account, after).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && id != afterID {
			return p, ErrPosition
		}
		if err != nil {
			return p, err
		}
	}
	p.Events = []json.RawMessage{}
	rows, err := tx.Query("SELECT payload FROM events WHERE account = ? AND seq > ? ORDER BY seq LIMIT ?", account, after, limit)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for size := 0; size < pageSize && rows.Next(); {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return p, err
		}
		size += len(payload)
		p.Events = append(p.Events, payload)
	}
	return p, rows.Err()
}
