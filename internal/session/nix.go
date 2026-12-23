package session

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/images"
)

const nixConfigLabel = "me.alexghr.pact.nix-config"

// Nix is runtime access to the shared daemon and store.
type Nix struct {
	Image     string
	Container string
	Volume    string
	Config    config.Nix
	release   func()
}

func (n *Nix) close() {
	if n != nil && n.release != nil {
		n.release()
		n.release = nil
	}
}

var sharedNix = newNixCoordinator()

// prepareNix starts or reuses the fixed shared service and reserves its
// configuration until the owning session or setup run finishes cleanup.
func prepareNix(ctx context.Context, cfg config.Nix) (Nix, error) {
	image, err := images.GetNixImageName(ctx)
	if err != nil {
		return Nix{}, fmt.Errorf("get nix image name: %w", err)
	}

	nix := Nix{Container: "pact-nix", Volume: "pact-nix", Image: image, Config: cfg}
	wantConfig := nixConfigHash(cfg)
	release, err := sharedNix.acquire(ctx, wantConfig, func(ctx context.Context) error {
		if err := volume(ctx, nix.Volume, nix.Volume, false); err != nil {
			return err
		}
		return sharedNix.startNixDaemon(ctx, nix, wantConfig)
	})
	if err != nil {
		return Nix{}, err
	}
	nix.release = release
	return nix, nil
}

// nixCoordinator serializes pact-nix reconciliation across session, setup, and
// refresh lifetimes and tracks in-process reservations so a concurrent launch
// cannot replace pact-nix while another run is building images, creating
// containers, or draining auth refreshes.
type nixCoordinator struct {
	reconcile chan struct{}
	mu        sync.Mutex
	hash      string
	count     int
}

func newNixCoordinator() *nixCoordinator {
	return &nixCoordinator{reconcile: make(chan struct{}, 1)}
}

func (c *nixCoordinator) acquire(ctx context.Context, wantHash string, prepare func(context.Context) error) (func(), error) {
	unlock, err := c.lockReconcile(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := c.checkCanUse(wantHash); err != nil {
		return nil, err
	}
	if err := prepare(ctx); err != nil {
		return nil, err
	}
	return c.reserve(wantHash), nil
}

// startNixDaemon reuses or creates the shared daemon on an existing volume.
// The container remains after errors and shutdown. Must be called under
// c.reconcile.
func (c *nixCoordinator) startNixDaemon(ctx context.Context, nix Nix, wantConfig string) error {
	name := nix.Container
	info, err := docker.Inspect(ctx, docker.ObjectContainer, name)

	var containerID string
	switch {
	case errors.Is(err, docker.ErrNotFound):
		image, err := images.BuildNixImage(ctx)
		if err != nil {
			return err
		}
		containerID, err = createNixDaemon(ctx, nix, image, wantConfig)
		if err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if info.Labels[ownershipLabel] != name {
			return fmt.Errorf("refusing unowned Docker container %s", name)
		}
		if info.Config.Image != nix.Image {
			return fmt.Errorf("incompatible Nix daemon %s: running image %s, this Pact requires %s; use the matching Pact version or stop all sessions and upgrade the daemon before retrying", name, info.Config.Image, nix.Image)
		}
		containerID = info.ID
		if info.Labels[nixConfigLabel] != wantConfig {
			containerID, err = c.recreateNixDaemonIfIdle(ctx, nix, info.ID, wantConfig)
			if err != nil {
				return err
			}
		}
	}

	if err := docker.StartContainer(ctx, containerID); err != nil {
		return err
	}
	readyCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		if _, err := docker.ExecOutput(readyCtx, containerID, "nix", "--store", "daemon", "store", "info"); err == nil {
			return nil
		}
		info, err := docker.Inspect(readyCtx, docker.ObjectContainer, containerID)
		if err != nil || !info.State.Running {
			var logs strings.Builder
			_ = docker.Logs(ctx, containerID, 20, docker.Streams{Stdout: &logs, Stderr: &logs})
			return errors.Join(fmt.Errorf("Nix daemon failed to start: %s", logs.String()), err)
		}
		select {
		case <-readyCtx.Done():
			return context.Cause(readyCtx)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *nixCoordinator) recreateNixDaemonIfIdle(ctx context.Context, nix Nix, containerID, configHash string) (string, error) {
	if err := c.checkIdle(ctx, nix, containerID); err != nil {
		return "", err
	}
	image, err := images.BuildNixImage(ctx)
	if err != nil {
		return "", err
	}
	if err := c.checkIdle(ctx, nix, containerID); err != nil {
		return "", err
	}
	// Keep the shared pact-nix volume intact; remove only the inspected container ID.
	if err := docker.RemoveContainer(ctx, containerID, true, false); err != nil {
		return "", fmt.Errorf("remove %s for Nix cache update: %w", nix.Container, err)
	}
	return createNixDaemon(ctx, nix, image, configHash)
}

func (c *nixCoordinator) checkIdle(ctx context.Context, nix Nix, containerID string) error {
	if active := c.activeCount(); active > 0 {
		return fmt.Errorf("cannot apply updated Nix cache config to %s while %d active session or setup run(s) use volume %s; stop active sessions and retry", nix.Container, active, nix.Volume)
	}
	ids, err := docker.ContainersUsingVolume(ctx, nix.Volume)
	if err != nil {
		return fmt.Errorf("check containers using volume %s: %w", nix.Volume, err)
	}
	if others := otherVolumeContainers(ids, containerID); len(others) > 0 {
		return fmt.Errorf("cannot apply updated Nix cache config to %s while %d other container(s) use volume %s; stop active sessions and retry", nix.Container, len(others), nix.Volume)
	}
	return nil
}

func (c *nixCoordinator) lockReconcile(ctx context.Context) (func(), error) {
	select {
	case c.reconcile <- struct{}{}:
		return func() { <-c.reconcile }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (c *nixCoordinator) checkCanUse(wantHash string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.count > 0 && c.hash != wantHash {
		return fmt.Errorf("cannot apply updated Nix cache config to pact-nix while %d active session or setup run(s) use volume pact-nix; stop active sessions and retry", c.count)
	}
	return nil
}

func (c *nixCoordinator) activeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

func (c *nixCoordinator) reserve(hash string) func() {
	c.mu.Lock()
	c.hash = hash
	c.count++
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.count--
			if c.count == 0 {
				c.hash = ""
			}
			c.mu.Unlock()
		})
	}
}

func createNixDaemon(ctx context.Context, nix Nix, image, configHash string) (string, error) {
	return docker.CreateContainer(ctx, docker.ContainerConfig{
		Name:    nix.Container,
		Image:   image,
		Restart: "unless-stopped",
		Labels: map[string]string{
			ownershipLabel: nix.Container,
			nixConfigLabel: configHash,
		},
		// Docker initializes an empty volume from upstream Nix's own store.
		Mounts: []docker.Mount{{Type: docker.MountVolume, Source: nix.Volume, Target: "/nix"}},
		Env:    nixDaemonEnv(nix.Config),
	})
}

func otherVolumeContainers(ids []string, selfID string) []string {
	var others []string
	for _, id := range ids {
		if id != selfID {
			others = append(others, id)
		}
	}
	return others
}

func nixDaemonEnv(cfg config.Nix) []string {
	env := []string{
		"HOST_UID=" + strconv.Itoa(os.Getuid()),
		"HOST_GID=" + strconv.Itoa(os.Getgid()),
	}
	if len(cfg.Substituters) > 0 {
		env = append(env, "PACT_NIX_SUBSTITUTERS="+strings.Join(cfg.Substituters, " "))
	}
	if len(cfg.TrustedPublicKeys) > 0 {
		env = append(env, "PACT_NIX_TRUSTED_PUBLIC_KEYS="+strings.Join(cfg.TrustedPublicKeys, " "))
	}
	return env
}

func nixConfigHash(cfg config.Nix) string {
	sum := sha256.New()
	writeList := func(name string, values []string) {
		fmt.Fprintf(sum, "%s\x00%d\x00", name, len(values))
		for _, v := range values {
			fmt.Fprintf(sum, "%d:%s\x00", len(v), v)
		}
	}
	writeList("substituters", cfg.Substituters)
	writeList("trustedPublicKeys", cfg.TrustedPublicKeys)
	return fmt.Sprintf("%x", sum.Sum(nil))
}
