package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// AppendEvent appends one row to the event stream. payload is marshalled to
// JSON; nil is stored as SQL NULL.
func (s *Store) AppendEvent(ctx context.Context, topic string, payload any) error {
	_, err := s.AppendEventRow(ctx, topic, payload)
	return err
}

// AppendEventRow returns the row written by this insert, including its SQLite ID.
func (s *Store) AppendEventRow(ctx context.Context, topic string, payload any) (registry.Event, error) {
	return insertEvent(ctx, s.db, topic, payload)
}

func appendEventTx(ctx context.Context, tx *sql.Tx, topic string, payload any) (int64, error) {
	row, err := insertEvent(ctx, tx, topic, payload)
	return row.ID, err
}

type eventWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertEvent(ctx context.Context, db eventWriter, topic string, payload any) (registry.Event, error) {
	body, err := marshalPayload(payload)
	if err != nil {
		return registry.Event{}, fmt.Errorf("append event %q: %w", topic, err)
	}
	at := time.Now().Unix()
	result, err := db.ExecContext(ctx, `INSERT INTO event (at, topic, payload) VALUES (?, ?, ?)`, at, topic, body)
	if err != nil {
		return registry.Event{}, fmt.Errorf("append event %q: %w", topic, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return registry.Event{}, fmt.Errorf("append event %q: last insert id: %w", topic, err)
	}
	return registry.Event{ID: id, At: &at, Topic: &topic, Payload: body}, nil
}

// LatestEventID returns the largest event id in the stream, or 0 when the
// stream is empty.
func (s *Store) LatestEventID(ctx context.Context) (int64, error) {
	var id sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM event`).Scan(&id); err != nil {
		return 0, fmt.Errorf("latest event id: %w", err)
	}
	if !id.Valid {
		return 0, nil
	}
	return id.Int64, nil
}

// CountEventsByTopic returns how many event rows carry topic. It is used by
// lifecycle.AdvanceAll to resume its rotation after a process restart (the
// number of closed automation.run rounds is a durable counter): only the count
// is needed, so the payload is never read.
func (s *Store) CountEventsByTopic(ctx context.Context, topic string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM event WHERE topic = ?`, topic).Scan(&count); err != nil {
		return 0, fmt.Errorf("count events %q: %w", topic, err)
	}
	return count, nil
}

// EventsSince returns the events with id greater than after, oldest first.
// A limit <= 0 means "no limit".
func (s *Store) EventsSince(ctx context.Context, after int64, limit int) ([]registry.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, at, topic, payload
FROM event
WHERE id > ?
ORDER BY id
LIMIT ?`, after, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("events since %d: %w", after, err)
	}
	defer rows.Close()

	var events []registry.Event
	for rows.Next() {
		var event registry.Event
		if err := rows.Scan(&event.ID, &event.At, &event.Topic, &event.Payload); err != nil {
			return nil, fmt.Errorf("events since %d: scan row: %w", after, err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("events since %d: %w", after, err)
	}
	return events, nil
}

// EventsBefore returns the events with id lower than before, newest first.
// `rk events recent` walks backwards with it to find the newest matching rows.
func (s *Store) EventsBefore(ctx context.Context, before int64, limit int) ([]registry.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, at, topic, payload
FROM event
WHERE id < ?
ORDER BY id DESC
LIMIT ?`, before, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("events before %d: %w", before, err)
	}
	defer rows.Close()

	var events []registry.Event
	for rows.Next() {
		var event registry.Event
		if err := rows.Scan(&event.ID, &event.At, &event.Topic, &event.Payload); err != nil {
			return nil, fmt.Errorf("events before %d: scan row: %w", before, err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("events before %d: %w", before, err)
	}
	return events, nil
}

// marshalPayload encodes a payload for a TEXT column. nil stays NULL.
func marshalPayload(payload any) (*string, error) {
	if payload == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	body := string(encoded)
	return &body, nil
}
