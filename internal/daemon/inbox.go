package daemon

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/alexghr/pact/internal/state"
)

// Intake works offline and can write through a different runtime directory.
// Check the shared catalogue, not external sources or a particular client socket.
func admitInbox(ctx context.Context, store *state.Store) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		_, claimed, err := store.ClaimInbox(ctx)
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "inbox admission: %v\n", err)
		}
		if claimed {
			continue // Fill the remaining slots without waiting another tick.
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
