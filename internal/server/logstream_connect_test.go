package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/logmon"
)

// connectWriter is a streaming ResponseWriter that is safe to read while the
// handler writes. onFirstWrite, if set, runs before the first body write.
type connectWriter struct {
	mu           sync.Mutex
	header       http.Header
	body         bytes.Buffer
	first        sync.Once
	onFirstWrite func()
}

func (w *connectWriter) Header() http.Header { return w.header }
func (w *connectWriter) WriteHeader(int)     {}
func (w *connectWriter) Flush()              {}

func (w *connectWriter) Write(b []byte) (int, error) {
	if w.onFirstWrite != nil {
		w.first.Do(w.onFirstWrite)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(b)
}

func (w *connectWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

// waitFor polls until the body contains want and reports whether it did.
func (w *connectWriter) waitFor(want string) bool {
	for range 200 {
		if strings.Contains(w.String(), want) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// startStream serves target into w until the test ends.
func startStream(t *testing.T, s *Server, target string, w *connectWriter) {
	t.Helper()
	w.header = http.Header{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil))
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("handler did not return after context cancel")
		}
	})
}

// waitClosed fails the test when ch is not closed in time.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Errorf("timed out waiting for %s", what)
	}
}

// writePublished writes line and returns once every current subscriber's
// queue holds it, so a later subscriber can no longer receive it.
func writePublished(t *testing.T, log *logmon.Monitor, line string) {
	t.Helper()
	published := make(chan struct{})
	var once sync.Once
	defer log.OnLogData(func(data []byte) {
		if bytes.Contains(data, []byte(line)) {
			once.Do(func() { close(published) })
		}
	})()
	log.Write([]byte(line + "\n"))
	waitClosed(t, published, line+" to be published")
}

// Lines written and published while the client is still receiving the history
// must reach it.
func TestServer_LogStream_KeepsLinesWrittenDuringConnect(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	log := s.logs.UpstreamLogs
	log.Write([]byte("HISTORY\n"))

	burst := strings.Repeat("BURST\n", 100)
	w := &connectWriter{onFirstWrite: func() {
		for range 100 {
			log.Write([]byte("BURST\n"))
		}
		writePublished(t, log, "DURING")
	}}
	startStream(t, s, "/logs/stream/upstream", w)

	if !w.waitFor("HISTORY") {
		t.Fatalf("history missing; body=%q", w.String())
	}
	log.Write([]byte("AFTER\n"))
	w.waitFor("AFTER")
	if got, want := w.String(), "HISTORY\n"+burst+"DURING\nAFTER\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// stallPublishing blocks log's publisher and leaves lines that are already in
// the history but not yet published. It returns every line written and a
// function that resumes publishing.
func stallPublishing(t *testing.T, log *logmon.Monitor) (lines []string, resume func()) {
	t.Helper()
	stalled, release := make(chan struct{}), make(chan struct{})
	var first, once sync.Once
	resume = func() { once.Do(func() { close(release) }) }
	stop := log.OnLogData(func([]byte) {
		first.Do(func() {
			close(stalled)
			<-release
		})
	})
	t.Cleanup(func() {
		resume()
		stop()
	})

	write := func(i int) {
		line := fmt.Sprintf("line-%04d;", i)
		lines = append(lines, line)
		log.Write([]byte(line))
	}
	write(0)
	waitClosed(t, stalled, "the subscriber to stall")
	// The stalled subscriber's queue takes 1000 lines; the rest wait.
	for i := 1; i <= 1100; i++ {
		write(i)
	}
	return lines, resume
}

// A line that is in the history but not yet published when the client connects
// must arrive once, on both log endpoints.
func TestServer_LogStreams_DoNotRepeatHistory(t *testing.T) {
	for name, target := range map[string]string{
		"logs stream": "/logs/stream/upstream",
		"log events":  "/api/events/logs?stream=upstream",
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
			lines, resume := stallPublishing(t, s.logs.UpstreamLogs)

			w := &connectWriter{}
			startStream(t, s, target, w)
			if !w.waitFor(lines[len(lines)-1]) {
				t.Fatal("history missing")
			}
			// /logs/stream once subscribed only after sending the history; give
			// such a handler time to do so, or it would miss the repeated lines.
			time.Sleep(100 * time.Millisecond)
			resume()
			s.logs.UpstreamLogs.Write([]byte("AFTER"))
			if !w.waitFor("AFTER") {
				t.Error("line written after connecting is missing")
			}

			body := w.String()
			for _, line := range lines {
				if n := strings.Count(body, line); n != 1 {
					t.Errorf("%s arrived %d times, want once", line, n)
				}
			}
		})
	}
}

// Live data that arrives while the history is being sent comes after it.
func TestServer_FollowLog_SendsHistoryFirst(t *testing.T) {
	log := logmon.NewWriter(io.Discard)
	log.Write([]byte("HISTORY\n"))

	var mu sync.Mutex
	var got []string
	live := make(chan struct{})
	cancel := followLog(log, false, func(data []byte) {
		if string(data) == "HISTORY\n" {
			writePublished(t, log, "LIVE")
			// Give a callback that does not wait the time to overtake.
			time.Sleep(50 * time.Millisecond)
		}
		mu.Lock()
		got = append(got, string(data))
		mu.Unlock()
		if string(data) == "LIVE\n" {
			close(live)
		}
	})
	defer cancel()

	waitClosed(t, live, "the live line")
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"HISTORY\n", "LIVE\n"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}
