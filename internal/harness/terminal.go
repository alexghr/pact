package harness

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// RunTerminal runs the native harness on the container PTY.
func RunTerminal(ctx context.Context, name string, args []string) error {
	return RunTerminalWithStop(ctx, nil, name, args, nil, nil)
}

// RunTerminalWithStop runs the native harness on the container PTY and sends
// SIGTERM without starting a WaitDelay kill timer if stop closes while the
// child is running. Parent context cancellation still escalates after WaitDelay.
// When env is non-empty, it replaces the child's inherited environment.
// started receives the native process ID before we wait for it to exit.
func RunTerminalWithStop(ctx context.Context, stop <-chan struct{}, name string, args []string, env []string, started func(int)) error {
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
	if err := command.Start(); err != nil {
		return err
	}
	if started != nil {
		started(command.Process.Pid)
	}
	if stop == nil {
		return command.Wait()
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

// IsIdleStopExit accepts normal exit or SIGTERM after the adapter has
// acknowledged the daemon's idle shutdown request.
func IsIdleStopExit(err error) bool {
	if err == nil {
		return true
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	if exitErr.ExitCode() == 128+int(syscall.SIGTERM) {
		return true
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
		return status.Signaled() && status.Signal() == syscall.SIGTERM
	}
	return false
}
