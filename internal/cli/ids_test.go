package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestParsePositiveIDs(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		ids, err := ParsePositiveIDs([]string{"12"})
		if err != nil {
			t.Fatalf("ParsePositiveIDs(single) = %v", err)
		}
		if !slices.Equal(ids, []int64{12}) {
			t.Fatalf("ids = %v, want [12]", ids)
		}
	})

	t.Run("multiple", func(t *testing.T) {
		ids, err := ParsePositiveIDs([]string{"12", "13", "14"})
		if err != nil {
			t.Fatalf("ParsePositiveIDs(multiple) = %v", err)
		}
		if !slices.Equal(ids, []int64{12, 13, 14}) {
			t.Fatalf("ids = %v, want [12 13 14]", ids)
		}
	})

	t.Run("empty", func(t *testing.T) {
		if _, err := ParsePositiveIDs(nil); err == nil {
			t.Fatal("ParsePositiveIDs(nil) succeeded, want error")
		}
	})

	t.Run("invalid", func(t *testing.T) {
		ids, err := ParsePositiveIDs([]string{"12", "abc", "0", "-3", "14"})
		if err == nil {
			t.Fatal("ParsePositiveIDs(invalid) succeeded, want error")
		}
		if ids != nil {
			t.Fatalf("ids = %v, want nil on error", ids)
		}
		for _, bad := range []string{`"abc"`, `"0"`, `"-3"`} {
			if !strings.Contains(err.Error(), bad) {
				t.Fatalf("error = %q, want mention of %s", err, bad)
			}
		}
	})
}
