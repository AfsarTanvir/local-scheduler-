package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

var (
	ErrUserNotFound = errors.New("user not found")
	ErrUserExists   = errors.New("a user with this email already exists")
)

// User is a person who logs in to the dashboard. An owner can change
// everything; a viewer can only look.
type User struct {
	ID           int64      `json:"id"`
	Email        string     `json:"email"`
	PasswordHash string     `json:"-"`
	Role         string     `json:"role"`
	CreatedAt    time.Time  `json:"createdAt"`
	DisabledAt   *time.Time `json:"disabledAt,omitempty"`
}

// Users keeps dashboard users and their sessions.
type Users interface {
	CreateUser(u User) (User, error)
	UserByEmail(email string) (User, error)
	ListUsers() ([]User, error)
	// DisableUser stops a user from logging in and ends their sessions.
	DisableUser(id int64, now time.Time) error
	// SetPassword changes a user's password hash and ends their sessions.
	SetPassword(id int64, hash string) error
	CreateSession(tokenHash []byte, userID int64, expires time.Time) error
	// SessionUser returns the user of a live session of an enabled user.
	SessionUser(tokenHash []byte, now time.Time) (User, error)
	DeleteSession(tokenHash []byte) error
}

const userColumns = `id, email, password_hash, role, created_at, disabled_at`

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	var created int64
	var disabled sql.NullInt64
	if err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.Role, &created, &disabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrUserNotFound
		}
		return User{}, err
	}
	u.CreatedAt = parseTime(created)
	u.DisabledAt = optTime(disabled)
	return u, nil
}

func (s *SQLite) CreateUser(u User) (User, error) {
	res, err := s.db.Exec(`INSERT INTO users (email, password_hash, role, created_at) VALUES (?, ?, ?, ?)`,
		u.Email, u.PasswordHash, u.Role, formatTime(u.CreatedAt))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: users.email") {
			return User{}, ErrUserExists
		}
		return User{}, err
	}
	u.ID, err = res.LastInsertId()
	u.CreatedAt = parseTime(formatTime(u.CreatedAt))
	return u, err
}

func (s *SQLite) UserByEmail(email string) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userColumns+` FROM users WHERE email = ?`, email))
}

func (s *SQLite) ListUsers() ([]User, error) {
	rows, err := s.db.Query(`SELECT ` + userColumns + ` FROM users ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, u)
	}
	return list, rows.Err()
}

func (s *SQLite) DisableUser(id int64, now time.Time) error {
	return s.changeUser(id, `UPDATE users SET disabled_at = coalesce(disabled_at, ?) WHERE id = ?`, formatTime(now), id)
}

func (s *SQLite) SetPassword(id int64, hash string) error {
	return s.changeUser(id, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
}

// changeUser runs an update of one user and ends the user's sessions.
func (s *SQLite) changeUser(id int64, query string, args ...any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) CreateSession(tokenHash []byte, userID int64, expires time.Time) error {
	// Expired sessions of anyone are removed here, so the table stays small.
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at < ?`, formatTime(time.Now())); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		tokenHash, userID, formatTime(expires))
	return err
}

func (s *SQLite) SessionUser(tokenHash []byte, now time.Time) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT u.id, u.email, u.password_hash, u.role, u.created_at, u.disabled_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND u.disabled_at IS NULL`, tokenHash, formatTime(now)))
}

func (s *SQLite) DeleteSession(tokenHash []byte) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}
