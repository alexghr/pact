package config

import (
	"testing"
	"time"
)

func TestCronOccurrences(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	utc := func(year int, month time.Month, day, hour, minute int) time.Time {
		return time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	}

	for _, tc := range []struct {
		name, expr string
		loc        *time.Location
		after      time.Time
		want       time.Time
	}{
		{"weekdays skip the weekend", "30 7 * * 1-5", time.UTC, utc(2026, 12, 18, 8, 0), utc(2026, 12, 21, 7, 30)},
		// A starred step leaves day of month unrestricted, so only Mondays run.
		{"Monday only", "0 9 */1 * 1", time.UTC, utc(2026, 12, 15, 0, 0), utc(2026, 12, 21, 9, 0)},
		{"day of month or weekday", "0 0 13 * 5", time.UTC, utc(2026, 12, 5, 0, 0), utc(2026, 12, 11, 0, 0)},
		{"steps and lists", "*/20 9,17 * * *", time.UTC, utc(2026, 12, 15, 9, 40), utc(2026, 12, 15, 17, 0)},
		{"huge step", "0 9 */9223372036854775807 * *", time.UTC, utc(2026, 12, 15, 0, 0), utc(2027, 1, 1, 9, 0)},
		{"leap day", "0 0 29 2 *", time.UTC, utc(2026, 3, 1, 0, 0), utc(2028, 2, 29, 0, 0)},
		{"time zone", "0 9 * * *", london, utc(2026, 7, 1, 0, 0), utc(2026, 7, 1, 8, 0)},
	} {
		schedule, err := parseCron(tc.expr, tc.loc)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := schedule.Next(tc.after); !got.Equal(tc.want) {
			t.Errorf("%s: Next(%s) = %s, want %s", tc.name, tc.after, got.UTC(), tc.want)
		}
	}
}

func TestParseCronRejectsInvalidExpressions(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "* * * * * *", "@daily", "60 * * * *", "* 24 * * *", "* * 0 * *",
		"* * * 13 *", "* * * * 7", "5-1 * * * *", "*/0 * * * *", "a * * * *"} {
		if _, err := parseCron(expr, time.UTC); err == nil {
			t.Errorf("parseCron(%q) succeeded", expr)
		}
	}
}
