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
	return RunTerminalWithStop(ctx, nil, name, args, nil)
}

// RunTerminalWithStop runs the native harness on the container PTY and sends
// SIGTERM without starting a WaitDelay kill timer if stop closes while the
// child is running. Parent context cancellation still escalates after WaitDelay.
// When env is non-empty, it replaces the child's inherited environment.
func RunTerminalWithStop(ctx context.Context, stop <-chan struct{}, name string, args []string, env []string) error {
	// Let the child handle terminal interrupts without terminating its Go parent.
	// Notify, rather than Ignore, keeps the child's SIGINT disposition intact.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)

	command := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		command.Env = env
	}
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 3 * time.Second
	if stop == nil {
		return command.Run()
	}
	if err := command.Start(); err != nil {
		return err
	}

	done := make(chan struct{})
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		select {
		case <-stop:
			_ = command.Process.Signal(syscall.SIGTERM)
		case <-done:
		}
	}()

	err := command.Wait()
	close(done)
	<-stopDone
	return err
}
