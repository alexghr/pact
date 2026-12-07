package harness

import "testing"

func TestParseName(t *testing.T) {
	for _, want := range Names() {
		if !want.Valid() {
			t.Errorf("%q.Valid() = false, want true", want)
		}
		got, err := ParseName("  " + string(want) + "\t")
		if err != nil || got != want {
			t.Errorf("ParseName(%q) = (%q, %v), want (%q, nil)", want, got, err, want)
		}
	}

	for _, bad := range []string{"", "   ", "codex", "PI", "Agy"} {
		if got, err := ParseName(bad); err == nil {
			t.Errorf("ParseName(%q) = %q, want error", bad, got)
		}
		if Name(bad).Valid() {
			t.Errorf("Name(%q).Valid() = true, want false", bad)
		}
	}
}

func TestActivityStateValid(t *testing.T) {
	for _, valid := range []ActivityState{
		ActivityUnknown,
		ActivityWorking,
		ActivityBlocked,
		ActivityIdle,
		ActivityStopping,
	} {
		if !valid.Valid() {
			t.Errorf("%q.Valid() = false, want true", valid)
		}
	}

	for _, bad := range []ActivityState{"", " ", " idle ", "IDLE", "paused"} {
		if bad.Valid() {
			t.Errorf("ActivityState(%q).Valid() = true, want false", bad)
		}
	}
}
