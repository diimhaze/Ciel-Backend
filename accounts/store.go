// Package accounts is the Ciel account: who a user is (verified by an OAuth
// provider), the sessions their devices hold, and the account-only data synced
// between them. Music writes (likes, follows, library) stay with the music
// service that owns them; this package never stores a second copy.
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNoSession covers an unknown, expired or revoked token alike: the client
// treats all three the same way (sign in again), so they are not told apart.
var ErrNoSession = errors.New("no session")

type User struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Avatar         string `json:"avatar,omitempty"`
	Provider       string `json:"provider"`
	CustomAvatar   bool   `json:"custom_avatar,omitempty"`
	AppLockEnabled *bool  `json:"app_lock_enabled,omitempty"`
}

type IdentityUpdate struct {
	Avatar         *string `json:"avatar"`
	AppLockEnabled *bool   `json:"app_lock_enabled"`
	// The name the person chose in the app; empty goes back to the provider's.
	Name *string `json:"name"`
}

type Session struct {
	User      User
	TokenHash string
	Device    string
	ExpiresAt time.Time
}

// Store is the account persistence. SQLite is the one implementation; the
// interface is where a hosted database would plug in.
type Store interface {
	UpsertUser(ctx context.Context, provider, subject, name, avatar string) (User, error)
	CreateSession(ctx context.Context, userID, device string, ttl time.Duration) (token string, expires time.Time, err error)
	Session(ctx context.Context, token string) (Session, error)
	RevokeSession(ctx context.Context, token string) error
	RevokeAllSessions(ctx context.Context, userID string) error
	DeleteUser(ctx context.Context, userID string) error
	Profile(ctx context.Context, userID string) (data []byte, updated time.Time, err error)
	PutProfile(ctx context.Context, userID string, data []byte) (time.Time, error)
	UpdateIdentity(ctx context.Context, userID string, update IdentityUpdate) (User, error)
}

type sqliteStore struct {
	db  *sql.DB
	now func() time.Time
}

const schema = `
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	subject TEXT NOT NULL,
	name TEXT NOT NULL,
	avatar TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	UNIQUE (provider, subject)
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	device TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE TABLE IF NOT EXISTS profiles (
	user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	data BLOB NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS account_identity (
	user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	custom_avatar TEXT,
	app_lock_enabled INTEGER,
	custom_name TEXT
);`

// OpenSQLite opens (and creates) the account database at path.
func OpenSQLite(path string) (Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// One writer at a time is all SQLite allows; a single connection keeps
	// callers queueing in Go instead of failing with SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	// Databases made before custom_name existed: CREATE TABLE IF NOT EXISTS leaves them as they were.
	if _, err := db.Exec(`ALTER TABLE account_identity ADD COLUMN custom_name TEXT`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, err
	}
	return &sqliteStore{db: db, now: time.Now}, nil
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Only the hash is stored, so a leaked database holds no usable tokens.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *sqliteStore) UpsertUser(ctx context.Context, provider, subject, name, avatar string) (User, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO users (id, provider, subject, name, avatar, created_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider, subject) DO UPDATE SET name = excluded.name, avatar = excluded.avatar
		RETURNING id`,
		randomToken(12), provider, subject, name, avatar, s.now().Unix(),
	).Scan(&id)
	if err != nil {
		return User{}, err
	}
	return s.user(ctx, id)
}

const identityColumns = `u.id, COALESCE(NULLIF(i.custom_name, ''), u.name), COALESCE(NULLIF(i.custom_avatar, ''), u.avatar), u.provider,
	COALESCE(i.custom_avatar <> '', FALSE), i.app_lock_enabled`

func (s *sqliteStore) user(ctx context.Context, id string) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT `+identityColumns+`
		FROM users u LEFT JOIN account_identity i ON i.user_id = u.id WHERE u.id = ?`, id).
		Scan(&u.ID, &u.Name, &u.Avatar, &u.Provider, &u.CustomAvatar, &u.AppLockEnabled)
	return u, err
}

func (s *sqliteStore) UpdateIdentity(ctx context.Context, userID string, update IdentityUpdate) (User, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO account_identity (user_id, custom_avatar, app_lock_enabled, custom_name) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET
			custom_avatar = COALESCE(excluded.custom_avatar, account_identity.custom_avatar),
			app_lock_enabled = COALESCE(excluded.app_lock_enabled, account_identity.app_lock_enabled),
			custom_name = COALESCE(excluded.custom_name, account_identity.custom_name)`,
		userID, update.Avatar, update.AppLockEnabled, update.Name)
	if err != nil {
		return User{}, err
	}
	return s.user(ctx, userID)
}

func (s *sqliteStore) CreateSession(ctx context.Context, userID, device string, ttl time.Duration) (string, time.Time, error) {
	now := s.now()
	// Expired rows from devices that never came back are dropped here rather
	// than by a sweeper: sign-ins are rare enough that this stays cheap.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now.Unix()); err != nil {
		return "", time.Time{}, err
	}
	token := randomToken(32)
	expires := now.Add(ttl)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, device, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		hashToken(token), userID, device, now.Unix(), expires.Unix())
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

func (s *sqliteStore) Session(ctx context.Context, token string) (Session, error) {
	if token == "" {
		return Session{}, ErrNoSession
	}
	var sess Session
	var expires int64
	sess.TokenHash = hashToken(token)
	err := s.db.QueryRowContext(ctx, `
		SELECT `+identityColumns+`, s.device, s.expires_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		LEFT JOIN account_identity i ON i.user_id = u.id WHERE s.token_hash = ?`, sess.TokenHash,
	).Scan(&sess.User.ID, &sess.User.Name, &sess.User.Avatar, &sess.User.Provider,
		&sess.User.CustomAvatar, &sess.User.AppLockEnabled, &sess.Device, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	sess.ExpiresAt = time.Unix(expires, 0)
	if !s.now().Before(sess.ExpiresAt) {
		return Session{}, ErrNoSession
	}
	return sess, nil
}

func (s *sqliteStore) RevokeSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(token))
	return err
}

func (s *sqliteStore) RevokeAllSessions(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

func (s *sqliteStore) DeleteUser(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID)
	return err
}

func (s *sqliteStore) Profile(ctx context.Context, userID string) ([]byte, time.Time, error) {
	var data []byte
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT data, updated_at FROM profiles WHERE user_id = ?`, userID).Scan(&data, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	return data, time.UnixMilli(updated), err
}

func (s *sqliteStore) PutProfile(ctx context.Context, userID string, data []byte) (time.Time, error) {
	now := s.now()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO profiles (user_id, data, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		userID, data, now.UnixMilli())
	return time.UnixMilli(now.UnixMilli()), err
}
