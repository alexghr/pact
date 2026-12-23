package docker

import (
	"context"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
)

type ContainerConfig struct {
	Name        string
	Image       string
	Network     string
	Restart     string
	Entrypoint  string
	User        string
	Command     []string
	Env         []string
	Labels      map[string]string
	Mounts      []Mount
	Privileged  bool
	TTY         bool
	Interactive bool
	Remove      bool
	Detach      bool
}

func EngineID(ctx context.Context) (string, error) {
	id, err := output(ctx, "info", "--format", "{{.ID}}")
	if err == nil && (id == "" || id == "<no value>") {
		err = fmt.Errorf("engine ID missing from docker info")
	}
	return id, err
}

// ContainerStopped only accepts absence or a terminal state. In particular, a
// created container might still receive a pending start from the old daemon.
func ContainerStopped(ctx context.Context, id string) (bool, error) {
	entry, err := output(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "id="+id, "--format", "{{.ID}} {{.State}}")
	if err != nil {
		return false, err
	}
	switch entry {
	case "", id + " exited", id + " dead":
		return true, nil
	default:
		return false, nil
	}
}

func CreateContainer(ctx context.Context, config ContainerConfig) (string, error) {
	return output(ctx, append([]string{"create"}, config.args()...)...)
}

func RunContainer(ctx context.Context, config ContainerConfig, streams Streams) error {
	return run(ctx, streams, append([]string{"run"}, config.args()...)...)
}

func StartContainer(ctx context.Context, id string) error {
	_, err := output(ctx, "start", id)
	return err
}

func WaitContainer(ctx context.Context, id string) (int, error) {
	code, err := output(ctx, "wait", id)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(code)
}

func RemoveContainer(ctx context.Context, id string, force, volumes bool) error {
	args := []string{"rm"}
	if force {
		args = append(args, "--force")
	}
	if volumes {
		args = append(args, "--volumes")
	}
	_, err := output(ctx, append(args, id)...)
	return err
}

func ContainersUsingVolume(ctx context.Context, volume string) ([]string, error) {
	ids, err := output(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "volume="+volume, "--format", "{{.ID}}")
	return strings.Fields(ids), err
}

func Exec(ctx context.Context, id string, command []string, streams Streams) error {
	args := []string{"exec"}
	if streams.Stdin != nil {
		args = append(args, "--interactive")
	}
	return run(ctx, streams, append(append(args, id), command...)...)
}

func ExecOutput(ctx context.Context, id string, command ...string) (string, error) {
	return output(ctx, append([]string{"exec", id}, command...)...)
}

func Logs(ctx context.Context, id string, tail int, streams Streams) error {
	args := []string{"logs"}
	if tail > 0 {
		args = append(args, "--tail", fmt.Sprint(tail))
	}
	return run(ctx, streams, append(args, id)...)
}

// MountType identifies a Docker container mount type.
type MountType string

const (
	MountBind   MountType = "bind"
	MountVolume MountType = "volume"
	MountTmpfs  MountType = "tmpfs"
)

type Mount struct {
	Type                    MountType
	Source, Target, Subpath string
	ReadOnly, NoCopy        bool
}

func (c ContainerConfig) args() []string {
	var args []string
	for _, option := range [][2]string{
		{"--name", c.Name}, {"--network", c.Network}, {"--restart", c.Restart},
		{"--entrypoint", c.Entrypoint}, {"--user", c.User},
	} {
		if option[1] != "" {
			args = append(args, option[:]...)
		}
	}
	for _, option := range []struct {
		enabled bool
		flag    string
	}{
		{c.Privileged, "--privileged"}, {c.TTY, "--tty"}, {c.Interactive, "--interactive"},
		{c.Remove, "--rm"}, {c.Detach, "--detach"},
	} {
		if option.enabled {
			args = append(args, option.flag)
		}
	}
	args = append(args, labelsArgs(c.Labels)...)
	for _, mount := range c.Mounts {
		fields := []string{"type=" + string(mount.Type)}
		if mount.Source != "" {
			fields = append(fields, "source="+mount.Source)
		}
		fields = append(fields, "target="+mount.Target)
		if mount.ReadOnly {
			fields = append(fields, "readonly")
		}
		if mount.NoCopy {
			fields = append(fields, "volume-nocopy")
		}
		if mount.Subpath != "" {
			fields = append(fields, "volume-subpath="+mount.Subpath)
		}
		var value strings.Builder
		writer := csv.NewWriter(&value)
		_ = writer.Write(fields)
		writer.Flush()
		args = append(args, "--mount", strings.TrimSuffix(value.String(), "\n"))
	}
	for _, env := range c.Env {
		args = append(args, "--env", env)
	}
	return append(append(args, c.Image), c.Command...)
}
