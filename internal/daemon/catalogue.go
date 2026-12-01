package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Socket ownership alone does not exclude a second daemon configured with
// another runtime directory and the same catalogue.
func lockCatalogue(path string) (*os.File, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve daemon catalogue: %w", err)
	}
	return lockDaemonPath(path)
}

// Keep the sidecar file in place: removing it could let two daemons lock
// different inodes for the same path. Closing the file releases the lock.
func lockDaemonPath(path string) (*os.File, error) {
	lock, err := os.OpenFile(path+".daemon.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another Pact daemon owns %s", path)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return lock, nil
}
