package session

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/agy"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/images"
)

// ValidateSetupBackend rejects harnesses that do not support pact setup.
func ValidateSetupBackend(backend harness.Name) error {
	switch backend {
	case harness.Agy:
		return nil
	case harness.Pi:
		return errors.New("pact setup is currently only supported for agy")
	default:
		return ValidateBackend(backend)
	}
}

// Setup represents one interactive daemon-owned harness setup execution.
type Setup struct {
	Backend          harness.Name
	harnessStateRoot string
	nix              Nix
	started          bool
}

// NewSetup validates the harness and prepares shared Nix before terminal attachment.
func NewSetup(ctx context.Context, harnessStateRoot string, backend harness.Name) (*Setup, error) {
	if err := ValidateSetupBackend(backend); err != nil {
		return nil, err
	}
	nix, err := PrepareNix(ctx)
	if err != nil {
		return nil, err
	}
	return &Setup{
		Backend:          backend,
		harnessStateRoot: harnessStateRoot,
		nix:              nix,
	}, nil
}

// StartTerminal runs interactive harness setup in a daemon-managed agent container.
func (s *Setup) StartTerminal(ctx context.Context, terminal Terminal) error {
	if s.started {
		return errors.New("setup run has already started")
	}
	s.started = true

	image, err := images.BuildAgentImage(ctx)
	if err != nil {
		return err
	}

	run := func(runCtx context.Context, configure func(*docker.ContainerConfig)) (runErr error) {
		agent := baseAgentContainer(image, s.nix)
		configure(&agent)
		agent.TTY, agent.Interactive = true, true

		id, err := docker.CreateContainer(runCtx, agent)
		if err != nil {
			return err
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			runErr = errors.Join(runErr, docker.RemoveContainer(cleanupCtx, id, true, true))
		}()

		_, err = docker.AttachTerminal(runCtx, id, terminal.Streams, terminal.Size, func() error {
			if terminal.Ready != nil {
				terminal.Ready(id)
			}
			return nil
		})
		return err
	}

	switch s.Backend {
	case harness.Agy:
		return agy.Setup(ctx, filepath.Join(s.harnessStateRoot, "agy"), run)
	default:
		return ValidateSetupBackend(s.Backend)
	}
}
