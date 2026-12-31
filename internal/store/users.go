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
	ErrLastOwner    = errors.New("this is the last active owner; make someone else an owner first")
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
	// DisableUser stops a user from logging in, ends their sessions and
	// deletes their AI key.
	// It refuses (ErrLastOwner) to disable the last active owner.
	DisableUser(id int64, now time.Time) error
	// SetRole makes a user an owner or a viewer. It refuses (ErrLastOwner)
	// to make the last active owner a viewer. Sessions stay: the role is
	// read again on every request.
	SetRole(id int64, role string) error
	// SetPassword changes a user's password hash and ends their sessions.
	// Unless the user did it themselves (own), it also deletes their AI key:
	// whoever knows the new password could spend it.
	SetPassword(id int64, hash string, own bool) error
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
	return s.changeUser(id, true, true, `UPDATE users SET disabled_at = coalesce(disabled_at, ?) WHERE id = ?`, formatTime(now), id)
}

func (s *SQLite) SetRole(id int64, role string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if role != "owner" {
		if err := checkNotLastOwner(tx, id); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE users SET role = ? WHERE id = ?`, role, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	return tx.Commit()
}

// checkNotLastOwner returns ErrLastOwner if user id is the only active
// owner. Run it in the same transaction as the change it guards.
func checkNotLastOwner(tx *sql.Tx, id int64) error {
	var isOwner, others int
	err := tx.QueryRow(`SELECT
		coalesce(sum(id = ?), 0),
		coalesce(sum(id != ?), 0)
		FROM users WHERE role = 'owner' AND disabled_at IS NULL`, id, id).Scan(&isOwner, &others)
	if err != nil {
		return err
	}
	if isOwner == 1 && others == 0 {
		return ErrLastOwner
	}
	return nil
}

func (s *SQLite) SetPassword(id int64, hash string, own bool) error {
	return s.changeUser(id, false, !own, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
}

// changeUser runs an update of one user and ends the user's sessions.
// With keepOwner it first refuses to change the last active owner; with
// dropAIKey it also deletes the user's AI key.
func (s *SQLite) changeUser(id int64, keepOwner, dropAIKey bool, query string, args ...any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if keepOwner {
		if err := checkNotLastOwner(tx, id); err != nil {
			return err
		}
	}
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
	if dropAIKey {
		if _, err := tx.Exec(`DELETE FROM user_ai_keys WHERE user_id = ?`, id); err != nil {
			return err
		}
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
