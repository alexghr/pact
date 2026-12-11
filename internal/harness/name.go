package harness

import (
	"errors"
	"fmt"
	"strings"
)

// Name identifies a supported agent harness.
type Name string

const (
	Pi     Name = "pi"
	Agy    Name = "agy"
	Claude Name = "claude"
)

// Names returns all supported harnesses in canonical order.
func Names() []Name {
	return []Name{Pi, Agy, Claude}
}

// Valid reports whether n is a supported harness name.
func (n Name) Valid() bool {
	switch n {
	case Pi, Agy, Claude:
		return true
	default:
		return false
	}
}

// ValidateSetup rejects harnesses that do not support pact setup.
func (n Name) ValidateSetup() error {
	switch n {
	case Agy, Claude:
		return nil
	case Pi:
		return errors.New("pact setup is currently only supported for agy and claude")
	default:
		return fmt.Errorf("unsupported harness %q (expected agy, claude, or pi)", n)
	}
}

// ParseName trims surrounding whitespace and validates a raw harness name.
func ParseName(raw string) (Name, error) {
	name := Name(strings.TrimSpace(raw))
	if !name.Valid() {
		return "", fmt.Errorf("invalid harness %q (expected agy, claude, or pi)", raw)
	}
	return name, nil
}
