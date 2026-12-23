package session

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/agy"
	"github.com/alexghr/pact/internal/claude"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/images"
)

// Setup represents one interactive daemon-owned harness setup execution.
type Setup struct {
	Backend    harness.Name
	harnessDir string
	nix        Nix
	started    bool
}

// NewSetup validates the harness and prepares shared Nix before terminal attachment.
func NewSetup(ctx context.Context, cfg config.HostConfig, backend harness.Name) (*Setup, error) {
	if err := backend.ValidateSetup(); err != nil {
		return nil, err
	}
	var dir string
	switch backend {
	case harness.Agy:
		dir = filepath.Join(cfg.HarnessStateRoot, "agy")
	case harness.Claude:
		dir = cfg.ClaudeDir
	}
	nix, err := prepareNix(ctx, cfg.Nix)
	if err != nil {
		return nil, err
	}
	return &Setup{
		Backend:    backend,
		harnessDir: dir,
		nix:        nix,
	}, nil
}

// Close releases the shared Nix reservation held for this setup run.
func (s *Setup) Close() {
	s.nix.close()
}

// StartTerminal runs interactive harness setup in a daemon-managed agent container.
func (s *Setup) StartTerminal(ctx context.Context, terminal Terminal) error {
	if s.started {
		return errors.New("setup run has already started")
	}
	s.started = true
	defer s.Close()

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
		return agy.Setup(ctx, s.harnessDir, run)
	case harness.Claude:
		return claude.Setup(ctx, s.harnessDir, run)
	default:
		return s.Backend.ValidateSetup()
	}
}
