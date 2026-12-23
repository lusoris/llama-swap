package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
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

// noFlushWriter hides the recorder's Flush method so the handler sees a
// writer that cannot stream.
type noFlushWriter struct {
	rec *httptest.ResponseRecorder
}

func (w noFlushWriter) Header() http.Header         { return w.rec.Header() }
func (w noFlushWriter) Write(b []byte) (int, error) { return w.rec.Write(b) }
func (w noFlushWriter) WriteHeader(code int)        { w.rec.WriteHeader(code) }

func TestServer_SSEWithoutFlusherSendsPlainError(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	rec := httptest.NewRecorder()
	// Call serveSSE directly: ServeHTTP's middleware wraps the writer in one
	// that flushes. The deadline bounds the stream if the check is missed.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/events", nil)
	s.serveSSE(noFlushWriter{rec}, req, "test", func(func(messageEnvelope)) func() { return func() {} })

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	// SendResponse sets its own Content-Type; the stream-only headers must
	// not ride along on the error.
	for _, h := range []string{"X-Accel-Buffering", "Connection", "Cache-Control"} {
		if v := rec.Header().Get(h); v != "" {
			t.Errorf("%s = %q on the error response, want unset", h, v)
		}
	}
}

func TestServer_LogStreamErrorsCarryNoStreamHeaders(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	for _, tc := range []struct {
		name      string
		monitor   string
		noFlusher bool
		logged    bool
		want      int
	}{
		{name: "no flusher", noFlusher: true, want: http.StatusInternalServerError},
		{name: "no flusher behind the access log", noFlusher: true, logged: true, want: http.StatusInternalServerError},
		{name: "unknown monitor", monitor: "no-such-model", want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The deadline bounds the stream if an error exit is missed.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/logs/stream", nil)
			req.SetPathValue("logMonitorID", tc.monitor)
			rec := httptest.NewRecorder()
			var w http.ResponseWriter = rec
			if tc.noFlusher {
				w = noFlushWriter{rec}
			}
			if tc.logged {
				w = &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			}
			s.handleLogStream(w, req)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			for _, h := range []string{"X-Accel-Buffering", "Transfer-Encoding", "X-Content-Type-Options"} {
				if v := rec.Header().Get(h); v != "" {
					t.Errorf("%s = %q on the error response, want unset", h, v)
				}
			}
		})
	}
}
