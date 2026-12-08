package session

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/state"
)

// RecoverExecutions reconciles unowned runs before daemon admission or resume.
// The caller holds the catalogue lock, so another Pact daemon cannot own them.
func RecoverExecutions(ctx context.Context, store *state.Store, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	executions, err := store.UnfinishedExecutions(ctx)
	if err != nil {
		return err
	}
	// An unavailable Docker engine must not prevent the daemon from serving
	// the catalogue. Keep uncertainty when the inspection budget expires.
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var engine string
	var engineErr error
	for _, execution := range executions {
		notStarted := execution.Status == state.Starting && execution.Engine.Valid && execution.Engine.String == "" && execution.ContainerID == ""
		stopped := notStarted
		var detail string
		switch {
		case notStarted:
			detail = "daemon stopped before starting the agent container"
		case !execution.Engine.Valid:
			detail = "previous Pact version did not record the agent container; verify that the old run stopped"
		case execution.Engine.String == "" || execution.ContainerID == "":
			detail = "agent container identity is missing"
		default:
			if engine == "" && engineErr == nil {
				engine, engineErr = docker.EngineID(probe)
			}
			var err error
			switch {
			case engineErr != nil:
				detail = fmt.Sprintf("cannot verify agent container %s: %v", execution.ContainerID, engineErr)
			case engine != execution.Engine.String:
				detail = fmt.Sprintf("agent container %s belongs to a different Docker engine", execution.ContainerID)
			default:
				stopped, err = docker.ContainerStopped(probe, execution.ContainerID)
				switch {
				case err != nil:
					detail = fmt.Sprintf("cannot verify agent container %s: %v", execution.ContainerID, err)
				case stopped:
					detail = "daemon stopped; agent container is no longer running (result unknown)"
				default:
					detail = fmt.Sprintf("agent container %s may still run without this daemon", execution.ContainerID)
				}
			}
		}
		if err := store.RecoverExecution(ctx, execution.ID, stopped, detail); err != nil {
			return fmt.Errorf("session %d, execution %d: %w", execution.SessionID, execution.ID, err)
		}
		if stopped {
			logger.Info("recovered unfinished execution",
				"session_id", execution.SessionID,
				"execution_id", execution.ID,
				"status", state.Interrupted,
				"detail", detail,
			)
		} else {
			logger.Warn("execution stop unconfirmed",
				"session_id", execution.SessionID,
				"execution_id", execution.ID,
				"status", state.StopUnconfirmed,
				"detail", detail,
			)
		}
	}
	return nil
}
