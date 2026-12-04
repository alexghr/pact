package harness

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// RunTerminal runs the native harness on the container PTY.
func RunTerminal(ctx context.Context, name string, args []string) error {
	// Let the child handle terminal interrupts without terminating its Go parent.
	// Notify, rather than Ignore, keeps the child's SIGINT disposition intact.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)

	command := exec.CommandContext(ctx, name, args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 3 * time.Second
	return command.Run()
}
