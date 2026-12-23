package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

var (
	ErrAppNotFound = errors.New("application not found")
	ErrAppExists   = errors.New("an application with this name already exists")
	ErrKeyNotFound = errors.New("key not found")
)

// App is an application: a group of jobs with its own API keys.
type App struct {
	ID        int64     `json:"-"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// Key is an API key of an application. The key itself is never stored,
// only its SHA-256 hash; Prefix (its first characters) identifies it.
type Key struct {
	ID         int64      `json:"id"`
	AppID      int64      `json:"-"`
	Prefix     string     `json:"prefix"`
	Hash       []byte     `json:"-"`
	App        string     `json:"app"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
}

// Apps keeps applications and their keys.
type Apps interface {
	// CreateApp adds an application, or returns ErrAppExists.
	CreateApp(name string, now time.Time) (App, error)
	// AppByName returns an application, or ErrAppNotFound.
	AppByName(name string) (App, error)
	// ListApps returns all applications by name; never nil.
	ListApps() ([]App, error)
	// DeleteApp removes an application with its jobs, runs and keys.
	DeleteApp(id int64) error
	// AddKey saves a new key of an application.
	AddKey(k Key) (Key, error)
	// Keys returns an application's keys, revoked ones included; never nil.
	Keys(appID int64) ([]Key, error)
	// KeyByPrefix returns the key with this prefix, or ErrKeyNotFound.
	KeyByPrefix(prefix string) (Key, error)
	// RevokeKey marks a key revoked, or returns ErrKeyNotFound.
	RevokeKey(appID, keyID int64, now time.Time) error
	// TouchKey records that a key was used, at most once a minute.
	TouchKey(keyID int64, now time.Time) error
	// SigningSecrets returns the secrets that sign an application's calls
	// at now: the current one, then the previous one while it still counts.
	SigningSecrets(appID int64, now time.Time) ([]string, error)
	// RotateSecret gives an application a new signing secret. The old one
	// keeps signing until now+grace. It returns the new secret.
	RotateSecret(appID int64, now time.Time, grace time.Duration) (string, error)
}

// NewSecret returns a new random signing secret.
func NewSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "whsec_" + hex.EncodeToString(b)
}

func (s *SQLite) SigningSecrets(appID int64, now time.Time) ([]string, error) {
	var cur string
	var prev sql.NullString
	var until sql.NullInt64
	err := s.db.QueryRow(`SELECT signing_secret, previous_secret, previous_until FROM applications WHERE id = ?`, appID).
		Scan(&cur, &prev, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAppNotFound
	}
	if err != nil {
		return nil, err
	}
	secrets := []string{cur}
	if prev.Valid && until.Valid && until.Int64 > formatTime(now) {
		secrets = append(secrets, prev.String)
	}
	return secrets, nil
}

func (s *SQLite) RotateSecret(appID int64, now time.Time, grace time.Duration) (string, error) {
	secret := NewSecret()
	res, err := s.db.Exec(`UPDATE applications SET previous_secret = signing_secret, previous_until = ?, signing_secret = ?
		WHERE id = ?`, formatTime(now.Add(grace)), secret, appID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrAppNotFound
	}
	return secret, nil
}

func (s *SQLite) CreateApp(name string, now time.Time) (App, error) {
	res, err := s.db.Exec(`INSERT INTO applications (name, created_at, signing_secret) VALUES (?, ?, ?)`,
		name, formatTime(now), NewSecret())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: applications.name") {
			return App{}, ErrAppExists
		}
		return App{}, err
	}
	id, err := res.LastInsertId()
	return App{ID: id, Name: name, CreatedAt: parseTime(formatTime(now))}, err
}

func (s *SQLite) AppByName(name string) (App, error) {
	var a App
	var created int64
	err := s.db.QueryRow(`SELECT id, name, created_at FROM applications WHERE name = ?`, name).Scan(&a.ID, &a.Name, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return App{}, ErrAppNotFound
	}
	a.CreatedAt = parseTime(created)
	return a, err
}

func (s *SQLite) ListApps() ([]App, error) {
	rows, err := s.db.Query(`SELECT id, name, created_at FROM applications ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []App{}
	for rows.Next() {
		var a App
		var created int64
		if err := rows.Scan(&a.ID, &a.Name, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTime(created)
		list = append(list, a)
	}
	return list, rows.Err()
}

func (s *SQLite) DeleteApp(id int64) error {
	res, err := s.db.Exec(`DELETE FROM applications WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAppNotFound
	}
	return nil
}

func (s *SQLite) AddKey(k Key) (Key, error) {
	res, err := s.db.Exec(`INSERT INTO api_keys (application_id, prefix, hash, label, created_at) VALUES (?, ?, ?, ?, ?)`,
		k.AppID, k.Prefix, k.Hash, k.Label, formatTime(k.CreatedAt))
	if err != nil {
		return Key{}, err
	}
	k.ID, err = res.LastInsertId()
	k.CreatedAt = parseTime(formatTime(k.CreatedAt))
	return k, err
}

const keyColumns = `id, application_id, (SELECT name FROM applications a WHERE a.id = application_id),
	prefix, hash, label, created_at, last_used_at, revoked_at`

func scanKey(row interface{ Scan(...any) error }) (Key, error) {
	var k Key
	var created int64
	var used, revoked sql.NullInt64
	if err := row.Scan(&k.ID, &k.AppID, &k.App, &k.Prefix, &k.Hash, &k.Label, &created, &used, &revoked); err != nil {
		return Key{}, err
	}
	k.CreatedAt = parseTime(created)
	k.LastUsedAt = optTime(used)
	k.RevokedAt = optTime(revoked)
	return k, nil
}

func optTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := parseTime(v.Int64)
	return &t
}

func (s *SQLite) Keys(appID int64) ([]Key, error) {
	rows, err := s.db.Query(`SELECT `+keyColumns+` FROM api_keys WHERE application_id = ? ORDER BY id`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Key{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, k)
	}
	return list, rows.Err()
}

func (s *SQLite) KeyByPrefix(prefix string) (Key, error) {
	k, err := scanKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM api_keys WHERE prefix = ?`, prefix))
	if errors.Is(err, sql.ErrNoRows) {
		return Key{}, ErrKeyNotFound
	}
	return k, err
}

func (s *SQLite) RevokeKey(appID, keyID int64, now time.Time) error {
	res, err := s.db.Exec(`UPDATE api_keys SET revoked_at = coalesce(revoked_at, ?) WHERE id = ? AND application_id = ?`,
		formatTime(now), keyID, appID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrKeyNotFound
	}
	return nil
}

func (s *SQLite) TouchKey(keyID int64, now time.Time) error {
	ms := formatTime(now)
	_, err := s.db.Exec(`UPDATE api_keys SET last_used_at = ?
		WHERE id = ? AND (last_used_at IS NULL OR last_used_at < ?)`, ms, keyID, ms-60_000)
	return err
}
