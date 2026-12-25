package app

import (
	"fmt"
	"os"
)

// acquireLock serializes mutations to a checkout. The lock lives beside the
// checkout (rather than inside it) so reset can atomically swap the directory
// on Windows, where an open file prevents renaming its containing directory.
func acquireLock(root string) (func(), error) {
	path := root + ".svn-lite.lock"
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("checkout is locked (%s); ensure no svn-lite process is running, then remove the stale lock if necessary", path)
		}
		return nil, err
	}
	_, writeErr := fmt.Fprintf(f, "pid=%d\n", os.Getpid())
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(path)
		return nil, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return nil, closeErr
	}
	return func() { _ = os.Remove(path) }, nil
}
