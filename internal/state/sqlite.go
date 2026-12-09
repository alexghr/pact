// Package state stores Pact's host-side catalogue independently of agent history.
package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/mattn/go-sqlite3"
)

type Store struct {
	db   *sql.DB
	path string
}

// Open creates missing parent directories, opens the host catalogue, and applies pending migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("catalogue path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create store directory: %w", err)
	}

	options := url.Values{
		"_journal_mode": {"WAL"},
		"_foreign_keys": {"on"},
		"_busy_timeout": {"5000"},
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: options.Encode(),
	}).String()
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open catalogue: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := connectCatalogue(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect catalogue: %w", err)
	}
	store := &Store{db: db, path: path}
	if err := store.migrate(ctx, migrations); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate catalogue: %w", err)
	}
	return store, nil
}

// Concurrent first connections can return SQLITE_BUSY while switching a fresh
// database to WAL, without waiting for SQLite's busy timeout.
func connectCatalogue(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err := db.PingContext(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sqliteErr, ok := errors.AsType[sqlite3.Error](err); !ok || sqliteErr.Code != sqlite3.ErrBusy {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *Store) Close() error {
	return s.db.Close()
}

// Path is the database location supplied by the caller.
func (s *Store) Path() string { return s.path }
