package oauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const lockRetryInterval = 25 * time.Millisecond

// LockFile acquires an exclusive POSIX flock on path, creating its parent
// directory (0700) and lock file (0600, refusing symlinks) as needed.
//
// The lock sidecar is left in place on unlock so concurrent processes always
// lock the same inode. Each open file description receives an independent BSD
// flock, serializing both goroutines and processes without a global mutex.
func LockFile(ctx context.Context, path string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("lock %s: %w", filepath.Base(path), err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod lock directory: %w", err)
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}

	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = file.Close()
				return nil, fmt.Errorf("lock %s: %w", filepath.Base(path), ctxErr)
			}
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", filepath.Base(path), err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", filepath.Base(path), ctxErr)
		}
		if ticker == nil {
			ticker = time.NewTicker(lockRetryInterval)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", filepath.Base(path), ctx.Err())
		case <-ticker.C:
		}
	}

	var once sync.Once
	return func() error {
		var closeErr error
		once.Do(func() {
			closeErr = file.Close()
		})
		return closeErr
	}, nil
}
