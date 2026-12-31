// Package docker implements Pact's Docker operations using the Docker CLI.
// Callers retain resource ownership, persistence, and recovery policy.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
)

var (
	ErrNotFound = errors.New("object not found")
)

type Streams struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// Info is an observation from Docker, without Pact-specific ownership policy.
type Info struct {
	ID, Image string
	Labels    map[string]string
	Config    struct {
		Image  string
		Labels map[string]string
	}
	State struct{ Running, Paused, Restarting bool }
}

// ObjectKind identifies a Docker object type inspected via the Docker CLI.
type ObjectKind string

const (
	ObjectContainer ObjectKind = "container"
	ObjectVolume    ObjectKind = "volume"
)

// Valid reports whether k is a supported Docker object kind.
func (k ObjectKind) Valid() bool {
	switch k {
	case ObjectContainer, ObjectVolume:
		return true
	default:
		return false
	}
}

// Inspect returns ErrNotFound if the object is missing
func Inspect(ctx context.Context, kind ObjectKind, name string) (Info, error) {
	if !kind.Valid() {
		return Info{}, fmt.Errorf("invalid docker object kind %q", kind)
	}
	data, err := output(ctx, string(kind), "inspect", "--format", "{{json .}}", name)
	if err != nil {
		exists, existsErr := Exists(ctx, kind, name)
		if existsErr != nil {
			return Info{}, errors.Join(err, existsErr)
		}

		if !exists {
			return Info{}, fmt.Errorf("%s %s: %w", kind, name, ErrNotFound)
		}

		return Info{}, err
	}

	var info Info
	if err := json.Unmarshal([]byte(data), &info); err != nil {
		return Info{}, err
	}
	if kind == ObjectContainer {
		info.Labels = info.Config.Labels
	}
	return info, nil
}

func Exists(ctx context.Context, kind ObjectKind, name string) (bool, error) {
	if !kind.Valid() {
		return false, fmt.Errorf("invalid docker object kind %q", kind)
	}
	var args []string

	safeName := "^" + regexp.QuoteMeta(name) + "$"
	switch kind {
	case ObjectContainer:
		args = []string{"container", "ls", "--all", "--filter", "name=" + safeName, "--format", "{{.Names}}"}
	case ObjectVolume:
		args = []string{"volume", "ls", "--filter", "name=" + safeName, "--format", "{{.Name}}"}
	}

	out, err := output(ctx, args...)
	if err != nil {
		return false, err
	}

	return out != "", nil
}

func labelsArgs(labels map[string]string) []string {
	var args []string
	for key, value := range labels {
		args = append(args, "--label", key+"="+value)
	}
	return args
}

func output(ctx context.Context, args ...string) (string, error) {
	return outputWithInput(ctx, nil, args...)
}

func outputWithInput(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = stdin
	data, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}

func run(ctx context.Context, streams Streams, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = streams.Stdin, streams.Stdout, streams.Stderr
	return cmd.Run()
}
