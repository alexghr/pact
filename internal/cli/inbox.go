package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// MaxInboxTextBytes caps file and standard input reads for inbox item text.
const MaxInboxTextBytes = 1 << 20

// ResolveInboxText resolves inbox item text from either filePath ("-" reads
// stdin) or a single positional argument. Exactly one source must be provided.
func ResolveInboxText(filePath string, args []string, stdin io.Reader) (string, error) {
	if filePath != "" {
		if len(args) > 0 {
			return "", errors.New("--file and text argument are mutually exclusive")
		}
		return readInboxText(filePath, stdin)
	}

	switch len(args) {
	case 0:
		return "", errors.New("inbox item text argument or --file is required")
	case 1:
		return args[0], nil
	default:
		return "", errors.New("expected a single inbox item text argument")
	}
}

func readInboxText(path string, stdin io.Reader) (string, error) {
	in := stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("read inbox text: %w", err)
		}
		defer file.Close()
		in = file
	}

	data, err := io.ReadAll(io.LimitReader(in, MaxInboxTextBytes+1))
	if err != nil {
		return "", fmt.Errorf("read inbox text: %w", err)
	}
	if len(data) > MaxInboxTextBytes {
		return "", fmt.Errorf("inbox text exceeds %d bytes", MaxInboxTextBytes)
	}
	return string(data), nil
}
