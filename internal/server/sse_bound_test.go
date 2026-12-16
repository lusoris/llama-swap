package server

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"testing"
	"time"
)

type failedSSEWriter struct {
	*httptest.ResponseRecorder
	writes int
}

func (w *failedSSEWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func TestServer_WriteSSEMessageSkipsFlushOnWriteError(t *testing.T) {
	w := &failedSSEWriter{ResponseRecorder: httptest.NewRecorder()}
	writeSSEMessage(w, w, messageEnvelope{Type: msgTypeActivity})
	if w.writes != 1 {
		t.Fatalf("writes = %d, want 1 attempt to write the frame", w.writes)
	}
	if w.Flushed {
		t.Fatal("flushed SSE message after write failed")
	}
}

type sseFrameRecorder struct {
	*httptest.ResponseRecorder
	firstFrame chan struct{}
}

func (w *sseFrameRecorder) Flush() {
	w.ResponseRecorder.Flush()
	if bytes.HasSuffix(w.Body.Bytes(), []byte("\n\n")) {
		select {
		case w.firstFrame <- struct{}{}:
		default:
		}
	}
}

// TestServer_SSEReturnsOnContextCancel checks that an active SSE handler
// returns after the request context is cancelled.
func TestServer_SSEReturnsOnContextCancel(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/events", nil)
	w := &sseFrameRecorder{httptest.NewRecorder(), make(chan struct{}, 1)}

	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()

	select {
	case <-w.firstFrame:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not flush the first SSE frame")
	}
	// The stream must still be open after its first frame; only the
	// cancellation below may end it.
	select {
	case <-done:
		t.Fatal("handler returned before the request context was cancelled")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return")
	}
}
