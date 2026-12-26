package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthAndReadinessEndpoints(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := NewStatus(5 * time.Minute)
	h := Handler(st, func() time.Time { return now })

	// /healthz always 200.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", rec.Code)
	}

	// /readyz initially 503.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("initial /readyz = %d, want 503", rec.Code)
	}

	// Ready once MQTT connected + poll succeeded.
	st.SetMQTTConnected(true)
	st.MarkPollSuccess(now)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ready /readyz = %d, want 200", rec.Code)
	}

	// Stale poll -> 503 again.
	now = now.Add(6 * time.Minute)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale /readyz = %d, want 503", rec.Code)
	}
}

func TestStartEmptyAddrAndLifecycle(t *testing.T) {
	st := NewStatus(time.Minute)

	// Empty address disables the health server and returns an already-closed channel.
	ch, err := Start(t.Context(), "", st)
	if err != nil {
		t.Fatalf("Start empty addr: %v", err)
	}
	if _, open := <-ch; open {
		t.Fatal("expected closed channel for empty addr")
	}

	// Already-cancelled context must fail to listen immediately.
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Start(cancelledCtx, "127.0.0.1:0", st); err == nil {
		t.Fatal("expected error when starting with cancelled context")
	}

	// Normal start and graceful shutdown via context cancellation.
	runCtx, stop := context.WithCancel(t.Context())
	errCh, err := Start(runCtx, "127.0.0.1:0", st)
	if err != nil {
		t.Fatalf("Start ephemeral addr: %v", err)
	}
	stop()
	select {
	case serveErr, open := <-errCh:
		if open && serveErr != nil {
			t.Fatalf("unexpected serve error on shutdown: %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for health server shutdown")
	}
}
