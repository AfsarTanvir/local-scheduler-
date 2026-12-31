//go:build !linux

package runner

// HideProcess does nothing here: only Linux has a simple way to do it.
func HideProcess() error { return nil }
