package store

import (
	"database/sql"
	"errors"
	"time"
)

// ErrNoAIKey means the user has not saved an AI provider key.
var ErrNoAIKey = errors.New("no AI key saved")

// AIKey is a user's own key for an AI provider. The store only ever sees
// it encrypted.
type AIKey struct {
	UserID    int64
	Provider  string
	Model     string
	Sealed    []byte
	Last4     string // the key's last characters, so its owner can recognize it
	UpdatedAt time.Time
}

// AIKeys keeps at most one AI key per user. Disabling a user deletes theirs,
// and so does someone else setting their password.
type AIKeys interface {
	// AIKey returns the user's key, or ErrNoAIKey.
	AIKey(userID int64) (AIKey, error)
	// PutAIKey saves the user's key, replacing any earlier one. It returns
	// ErrUserNotFound if the user is disabled.
	PutAIKey(k AIKey) error
	// SetAIModel changes only the model of key k, as read before. It
	// returns ErrNoAIKey if that key was replaced or deleted meanwhile.
	SetAIModel(k AIKey, model string, now time.Time) error
	// DeleteAIKey removes the user's key, or returns ErrNoAIKey.
	DeleteAIKey(userID int64) error
}

func (s *SQLite) AIKey(userID int64) (AIKey, error) {
	k := AIKey{UserID: userID}
	var updated int64
	err := s.db.QueryRow(`SELECT provider, model, sealed_key, last4, updated_at FROM user_ai_keys WHERE user_id = ?`, userID).
		Scan(&k.Provider, &k.Model, &k.Sealed, &k.Last4, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return AIKey{}, ErrNoAIKey
	}
	k.UpdatedAt = parseTime(updated)
	return k, err
}

func (s *SQLite) PutAIKey(k AIKey) error {
	res, err := s.db.Exec(`INSERT INTO user_ai_keys (user_id, provider, model, sealed_key, last4, updated_at)
		SELECT id, ?, ?, ?, ?, ? FROM users WHERE id = ? AND disabled_at IS NULL
		ON CONFLICT (user_id) DO UPDATE SET provider = excluded.provider, model = excluded.model,
			sealed_key = excluded.sealed_key, last4 = excluded.last4, updated_at = excluded.updated_at`,
		k.Provider, k.Model, k.Sealed, k.Last4, formatTime(k.UpdatedAt), k.UserID)
	return oneRow(res, err, ErrUserNotFound)
}

func (s *SQLite) SetAIModel(k AIKey, model string, now time.Time) error {
	res, err := s.db.Exec(`UPDATE user_ai_keys SET model = ?, updated_at = ? WHERE user_id = ? AND sealed_key = ?`,
		model, formatTime(now), k.UserID, k.Sealed)
	return oneRow(res, err, ErrNoAIKey)
}

// oneRow turns "no row was changed" into none.
func oneRow(res sql.Result, err, none error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return none
	}
	return nil
}

func (s *SQLite) DeleteAIKey(userID int64) error {
	res, err := s.db.Exec(`DELETE FROM user_ai_keys WHERE user_id = ?`, userID)
	return oneRow(res, err, ErrNoAIKey)
}
