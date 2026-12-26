// Package health exposes lightweight /healthz (liveness) and /readyz (readiness)
// HTTP probes for Kubernetes deployments.
package health

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// Status tracks live/ready state for HTTP probes.
type Status struct {
	mqttConnected  atomic.Bool
	cloudConnected atomic.Bool
	lastPollUnix   atomic.Int64
	maxStale       time.Duration
}

// NewStatus creates a probe state tracker. maxStale defines how old the last
// successful poll may be before /readyz returns 503 (e.g. 5 * fastPollInterval).
func NewStatus(maxStale time.Duration) *Status {
	if maxStale <= 0 {
		maxStale = 5 * time.Minute
	}
	return &Status{maxStale: maxStale}
}

func (s *Status) SetMQTTConnected(v bool)  { s.mqttConnected.Store(v) }
func (s *Status) SetCloudConnected(v bool) { s.cloudConnected.Store(v) }
func (s *Status) MarkPollSuccess(t time.Time) {
	s.lastPollUnix.Store(t.Unix())
	s.cloudConnected.Store(true)
}

func (s *Status) IsReady(now time.Time) bool {
	if !s.mqttConnected.Load() || !s.cloudConnected.Load() {
		return false
	}
	last := s.lastPollUnix.Load()
	if last == 0 {
		return false
	}
	return now.Sub(time.Unix(last, 0)) <= s.maxStale
}

// Handler returns an http.Handler serving /healthz and /readyz.
func Handler(status *Status, now func() time.Time) http.Handler {
	if now == nil {
		now = time.Now
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		ready := status.IsReady(now())
		code := http.StatusOK
		state := "ready"
		if !ready {
			code = http.StatusServiceUnavailable
			state = "not_ready"
		}
		writeJSON(w, code, map[string]any{
			"status":          state,
			"mqtt_connected":  status.mqttConnected.Load(),
			"cloud_connected": status.cloudConnected.Load(),
		})
	})
	return mux
}

// Start runs the health HTTP server until ctx is cancelled.
func Start(ctx context.Context, addr string, status *Status) (<-chan error, error) {
	if addr == "" {
		ch := make(chan error)
		close(ch)
		return ch, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           Handler(status, nil),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		defer close(errCh)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		case <-serveDone:
		}
	}()
	return errCh, nil
}

func writeJSON(w http.ResponseWriter, code int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
