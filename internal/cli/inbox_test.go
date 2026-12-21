package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveInboxText(t *testing.T) {
	t.Run("positional", func(t *testing.T) {
		for _, want := range []string{"Fix the build", "-"} {
			got, err := ResolveInboxText("", []string{want}, nil)
			if err != nil || got != want {
				t.Fatalf("ResolveInboxText(%q) = (%q, %v), want (%q, nil)", want, got, err, want)
			}
		}
	})

	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "prompt.md")
		want := "# Plan\n\nCheck `$PATH` and 'quotes'.\n"
		if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}

		got, err := ResolveInboxText(path, nil, nil)
		if err != nil || got != want {
			t.Fatalf("ResolveInboxText(file) = (%q, %v), want (%q, nil)", got, err, want)
		}
	})

	t.Run("stdin", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })

		want := "Line 1\nLine 2\n"
		if _, err := w.WriteString(want); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		got, err := ResolveInboxText("-", nil, r)
		if err != nil || got != want {
			t.Fatalf("ResolveInboxText(stdin) = (%q, %v), want (%q, nil)", got, err, want)
		}
	})

	t.Run("mutual exclusion", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "prompt.md")
		if err := os.WriteFile(path, []byte("from file"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveInboxText(path, []string{"inline"}, nil); err == nil {
			t.Fatal("ResolveInboxText(file + arg) succeeded, want error")
		}

		// Keep the write end open to confirm mutual exclusion fails before reading stdin.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = w.Close()
			_ = r.Close()
		})
		if _, err := ResolveInboxText("-", []string{"inline"}, r); err == nil {
			t.Fatal("ResolveInboxText(stdin + arg) succeeded, want error")
		}
	})

	t.Run("missing or extra positional args", func(t *testing.T) {
		if _, err := ResolveInboxText("", nil, nil); err == nil {
			t.Fatal("ResolveInboxText(empty) succeeded, want error")
		}
		if _, err := ResolveInboxText("", []string{"one", "two"}, nil); err == nil {
			t.Fatal("ResolveInboxText(two args) succeeded, want error")
		}
	})

	t.Run("missing file and directory", func(t *testing.T) {
		dir := t.TempDir()
		_, err := ResolveInboxText(filepath.Join(dir, "missing.md"), nil, nil)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing file err = %v, want os.ErrNotExist", err)
		}

		if _, err := ResolveInboxText(dir, nil, nil); err == nil {
			t.Fatal("ResolveInboxText(dir) succeeded, want error")
		}
	})

	t.Run("size limit", func(t *testing.T) {
		exact := strings.Repeat("a", MaxInboxTextBytes)
		got, err := ResolveInboxText("-", nil, strings.NewReader(exact))
		if err != nil || len(got) != MaxInboxTextBytes {
			t.Fatalf("exact limit = (len %d, %v), want (len %d, nil)", len(got), err, MaxInboxTextBytes)
		}

		oversized := strings.Repeat("a", MaxInboxTextBytes+1)
		if _, err := ResolveInboxText("-", nil, strings.NewReader(oversized)); err == nil {
			t.Fatal("oversized stdin succeeded, want error")
		}

		path := filepath.Join(t.TempDir(), "oversized.txt")
		if err := os.WriteFile(path, []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveInboxText(path, nil, nil); err == nil {
			t.Fatal("oversized file succeeded, want error")
		}
	})
}
