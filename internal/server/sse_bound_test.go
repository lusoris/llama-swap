package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

// TestServer_SSEReturnsOnContextCancel proves the bounded loop: cancel the
// request context shortly after the handler starts and confirm the handler is
// guaranteed to return (no infinite loop). Run without the fix to verify the
// bound is necessary.
func TestServer_SSEReturnsOnContextCancel(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/events", nil).WithContext(ctx)
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return")
	}
}
