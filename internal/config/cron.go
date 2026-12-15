package config

import (
	"errors"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Require five fields; ParseStandard also accepts descriptors such as
// @daily and a timezone prefix, but Pact takes the timezone separately.
func parseCron(expr string, loc *time.Location) (cron.Schedule, error) {
	if len(strings.Fields(expr)) != 5 {
		return nil, errors.New("expected 5 fields: minute hour day-of-month month day-of-week")
	}
	return cron.ParseStandard("CRON_TZ=" + loc.String() + " " + expr)
}
