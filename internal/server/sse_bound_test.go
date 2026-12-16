package server

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("GET", "/api/events", nil).WithContext(ctx)
	w := &sseFrameRecorder{httptest.NewRecorder(), make(chan struct{}, 1)}

	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()

	select {
	case <-w.firstFrame:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not flush the first SSE frame")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return")
	}
}
