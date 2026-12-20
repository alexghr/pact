package cli

import (
	"errors"
	"fmt"
	"strconv"
)

// ParsePositiveIDs parses one or more positive item IDs from CLI arguments.
func ParsePositiveIDs(args []string) ([]int64, error) {
	if len(args) == 0 {
		return nil, errors.New("at least one positive inbox item ID is required")
	}

	ids := make([]int64, 0, len(args))
	var errs []error
	for _, arg := range args {
		parsed, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || parsed <= 0 {
			errs = append(errs, fmt.Errorf("invalid inbox item ID %q (must be a positive integer)", arg))
			continue
		}
		ids = append(ids, parsed)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return ids, nil
}
