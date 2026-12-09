package harness

import (
	"errors"
	"fmt"
	"strings"
)

// Name identifies a supported agent harness.
type Name string

const (
	Pi  Name = "pi"
	Agy Name = "agy"
)

// Names returns all supported harnesses in canonical order.
func Names() []Name {
	return []Name{Pi, Agy}
}

// Valid reports whether n is a supported harness name.
func (n Name) Valid() bool {
	switch n {
	case Pi, Agy:
		return true
	default:
		return false
	}
}

// ValidateSetup rejects harnesses that do not support pact setup.
func (n Name) ValidateSetup() error {
	switch n {
	case Agy:
		return nil
	case Pi:
		return errors.New("pact setup is currently only supported for agy")
	default:
		return fmt.Errorf("unsupported harness %q (expected agy or pi)", n)
	}
}

// ParseName trims surrounding whitespace and validates a raw harness name.
func ParseName(raw string) (Name, error) {
	switch Name(strings.TrimSpace(raw)) {
	case Pi:
		return Pi, nil
	case Agy:
		return Agy, nil
	default:
		return "", fmt.Errorf("invalid harness %q (expected agy or pi)", raw)
	}
}
