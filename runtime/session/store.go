package session

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"
)

// Store keeps sessions under a key, which is the hash of the id in the cookie.
type Store interface {
	Create(ctx context.Context, key []byte, s *Session) error
	// Get returns ErrNotFound for a key it does not have.
	Get(ctx context.Context, key []byte) (*Session, error)
	// Update writes what change did to a session, unless change returns false. Nobody
	// else changes the session in between. It returns ErrNotFound like Get.
	Update(ctx context.Context, key []byte, change func(*Session) bool) error
	// Delete is no error for a key it does not have.
	Delete(ctx context.Context, key []byte) error
	DeleteSubject(ctx context.Context, subject string) error
	// DeleteExpired removes sessions whose ExpiresAt is not after now.
	DeleteExpired(ctx context.Context, now time.Time) error
}

type memoryStore struct {
	mu       sync.Mutex
	sessions map[string]Session
}

// NewMemoryStore keeps sessions in this process, for tests: everybody is signed out
// when it ends, and other replicas do not know them.
func NewMemoryStore() Store { return &memoryStore{sessions: map[string]Session{}} }

func (m *memoryStore) Create(_ context.Context, key []byte, s *Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[string(key)] = clone(*s)
	return nil
}

func (m *memoryStore) Get(_ context.Context, key []byte) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[string(key)]
	if !ok {
		return nil, ErrNotFound
	}
	s = clone(s)
	return &s, nil
}

func (m *memoryStore) Update(_ context.Context, key []byte, change func(*Session) bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[string(key)]
	if !ok {
		return ErrNotFound
	}
	if s = clone(s); change(&s) {
		m.sessions[string(key)] = clone(s)
	}
	return nil
}

func (m *memoryStore) Delete(_ context.Context, key []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, string(key))
	return nil
}

func (m *memoryStore) DeleteSubject(_ context.Context, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.sessions, func(_ string, s Session) bool { return s.Subject == subject })
	return nil
}

func (m *memoryStore) DeleteExpired(_ context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.sessions, func(_ string, s Session) bool { return !s.ExpiresAt.After(now) })
	return nil
}

func clone(s Session) Session {
	s.Data, s.Secret, s.key = maps.Clone(s.Data), bytes.Clone(s.Secret), nil
	return s
}

// Schema is the table that NewPostgresStore uses. The name leaves "sessions" to the
// application. Put it where the project keeps its schema.
const Schema = `CREATE TABLE auth_sessions (
    id_hash       bytea       PRIMARY KEY,
    subject       text        NOT NULL,
    data          jsonb       NOT NULL,
    csrf_token    text        NOT NULL,
    auth_time     timestamptz NOT NULL,
    expires_at    timestamptz NOT NULL,
    ends_at       timestamptz NOT NULL,
    secret        bytea,
    check_at      timestamptz NOT NULL,
    failing_since timestamptz
);
CREATE INDEX auth_sessions_subject ON auth_sessions (subject);
CREATE INDEX auth_sessions_expires_at ON auth_sessions (expires_at);
`

type postgresStore struct{ db *sql.DB }

// NewPostgresStore keeps sessions in the table of Schema.
func NewPostgresStore(db *sql.DB) Store { return postgresStore{db} }

func (p postgresStore) Create(ctx context.Context, key []byte, s *Session) error {
	return p.write(ctx, p.db, `INSERT INTO auth_sessions
		(id_hash, subject, data, csrf_token, auth_time, expires_at, ends_at, secret, check_at, failing_since)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, key, s)
}

func (p postgresStore) Get(ctx context.Context, key []byte) (*Session, error) {
	return p.read(ctx, p.db, "", key)
}

func (p postgresStore) Update(ctx context.Context, key []byte, change func(*Session) bool) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = tx.Rollback() }()
	s, err := p.read(ctx, tx, " FOR UPDATE", key)
	if err != nil {
		return err
	}
	if !change(s) {
		return nil
	}
	if err := p.write(ctx, tx, `UPDATE auth_sessions SET
		subject = $2, data = $3, csrf_token = $4, auth_time = $5, expires_at = $6, ends_at = $7,
		secret = $8, check_at = $9, failing_since = $10 WHERE id_hash = $1`, key, s); err != nil {
		return err
	}
	return failed(tx.Commit())
}

func (p postgresStore) Delete(ctx context.Context, key []byte) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE id_hash = $1`, key)
	return failed(err)
}

func (p postgresStore) DeleteSubject(ctx context.Context, subject string) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE subject = $1`, subject)
	return failed(err)
}

func (p postgresStore) DeleteExpired(ctx context.Context, now time.Time) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE expires_at <= $1`, now)
	return failed(err)
}

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (postgresStore) read(ctx context.Context, q querier, lock string, key []byte) (*Session, error) {
	var s Session
	var data []byte
	var failing sql.NullTime
	err := q.QueryRowContext(ctx, `SELECT subject, data, csrf_token, auth_time, expires_at, ends_at,
		secret, check_at, failing_since FROM auth_sessions WHERE id_hash = $1`+lock, key).
		Scan(&s.Subject, &data, &s.CSRFToken, &s.AuthTime, &s.ExpiresAt, &s.EndsAt, &s.Secret, &s.CheckAt, &failing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(data, &s.Data)
	}
	if err != nil {
		return nil, failed(err)
	}
	s.FailingSince = failing.Time
	return &s, nil
}

// write runs a statement whose $1 is the key and $2 to $10 are the columns of s.
func (postgresStore) write(ctx context.Context, q querier, statement string, key []byte, s *Session) error {
	data, err := json.Marshal(s.Data)
	if err == nil {
		_, err = q.ExecContext(ctx, statement, key, s.Subject, string(data), s.CSRFToken, s.AuthTime,
			s.ExpiresAt, s.EndsAt, s.Secret, s.CheckAt, sql.NullTime{Time: s.FailingSince, Valid: !s.FailingSince.IsZero()})
	}
	return failed(err)
}

func failed(err error) error {
	if err != nil {
		return fmt.Errorf("session: store: %w", err)
	}
	return nil
}
