//go:build windows

package store

import (
	"fmt"
	"os"
)

// lockFile opens path+".lock" with no sharing allowed (Windows refuses a
// second open while the first is held), so a second scheduler on the same
// database refuses to start.
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
	if err == nil {
		return f, nil
	}
	if os.IsExist(err) {
		// Left by a crash, or held: try to remove it; Windows refuses while it is open.
		if os.Remove(path+".lock") == nil {
			return os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
		}
	}
	return nil, fmt.Errorf("%w: %s is used by another running scheduler", ErrLocked, path)
}
