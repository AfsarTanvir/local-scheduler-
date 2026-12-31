package keybox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	b, err := New(strings.Repeat("s", MinSecretLen))
	if err != nil {
		t.Fatal(err)
	}
	const key = "AIza-very-secret"
	one, two := b.Seal(key, "user:1"), b.Seal(key, "user:1")
	if bytes.Equal(one, two) || bytes.Contains(one, []byte(key)) {
		t.Fatal("sealed data repeats or shows the key")
	}
	if got, err := b.Open(one, "user:1"); err != nil || got != key {
		t.Fatalf("open: %q %v", got, err)
	}
	other, _ := New(strings.Repeat("t", MinSecretLen))
	changed := bytes.Clone(one)
	changed[len(changed)-1] ^= 1
	for name, err := range map[string]error{
		"other owner":  second(b.Open(one, "user:2")),
		"other secret": second(other.Open(one, "user:1")),
		"changed":      second(b.Open(changed, "user:1")),
		"too short":    second(b.Open(one[:5], "user:1")),
		"empty":        second(b.Open(nil, "user:1")),
	} {
		if !errors.Is(err, ErrOpen) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func second(_ string, err error) error { return err }

func TestShortSecretRefused(t *testing.T) {
	if _, err := New(strings.Repeat("s", MinSecretLen-1)); err == nil {
		t.Fatal("accepted")
	}
}
