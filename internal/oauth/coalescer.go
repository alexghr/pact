package oauth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

const defaultRefreshTimeout = 60 * time.Second

// ErrClosed is returned when a refresh is requested after Close.
var ErrClosed = errors.New("oauth refresher closed")

type refreshJob[T any] struct {
	done    chan struct{}
	result  T
	err     error
	waiters int
}

// Coalescer runs one refresh job at a time, sharing its result with concurrent
// callers. The refresh callback owns any locking across processes and retries.
type Coalescer[T any] struct {
	refresh func(context.Context) (T, error)
	timeout time.Duration
	mu      sync.Mutex
	active  *refreshJob[T]
	closed  bool
}

// NewCoalescer uses a 60-second timeout when timeout is nonpositive.
func NewCoalescer[T any](timeout time.Duration, refresh func(context.Context) (T, error)) *Coalescer[T] {
	if timeout <= 0 {
		timeout = defaultRefreshTimeout
	}
	return &Coalescer[T]{refresh: refresh, timeout: timeout}
}

// Value waits for the shared refresh job without cancelling it if the caller leaves.
func (r *Coalescer[T]) Value(ctx context.Context) (T, error) {
	var zero T
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return zero, ErrClosed
	}
	job := r.active
	if job == nil {
		job = &refreshJob[T]{done: make(chan struct{})}
		r.active = job
		go r.runJob(context.WithoutCancel(ctx), job)
	}
	job.waiters++
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		job.waiters--
		r.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-job.done:
		return job.result, job.err
	}
}

func (r *Coalescer[T]) runJob(ctx context.Context, job *refreshJob[T]) {
	// Keep the initiating request's values, but finish persisting a rotated
	// refresh token even if that caller disconnects.
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	job.result, job.err = r.refresh(ctx)

	r.mu.Lock()
	r.active = nil
	close(job.done)
	r.mu.Unlock()
}

// Handler serves refresh results over POST with Cache-Control: no-store.
// Callbacks write the protocol-specific success or failure response.
func (r *Coalescer[T]) Handler(writeResult func(http.ResponseWriter, T), writeError func(http.ResponseWriter, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		result, err := r.Value(req.Context())
		if err != nil {
			if ctxErr := req.Context().Err(); ctxErr != nil && errors.Is(err, ctxErr) {
				return
			}
			writeError(w, err)
			return
		}
		writeResult(w, result)
	})
}

// Close rejects new refresh requests and waits for any active job.
func (r *Coalescer[T]) Close() {
	r.mu.Lock()
	r.closed = true
	job := r.active
	r.mu.Unlock()
	if job != nil {
		<-job.done
	}
}

// Closed reports whether Close has been called.
func (r *Coalescer[T]) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// Waiters reports how many callers are currently awaiting an in-flight refresh.
func (r *Coalescer[T]) Waiters() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		return 0
	}
	return r.active.waiters
}
