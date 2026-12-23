package logmon

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLogMonitor(t *testing.T) {
	logMonitor := NewWriter(io.Discard)

	var wg sync.WaitGroup

	client1Messages := make([]byte, 0)
	client2Messages := make([]byte, 0)

	defer logMonitor.OnLogData(func(data []byte) {
		client1Messages = append(client1Messages, data...)
		wg.Done()
	})()

	defer logMonitor.OnLogData(func(data []byte) {
		client2Messages = append(client2Messages, data...)
		wg.Done()
	})()

	wg.Add(6) // 2 x 3 writes

	logMonitor.Write([]byte("1"))
	logMonitor.Write([]byte("2"))
	logMonitor.Write([]byte("3"))

	wg.Wait()

	expectedHistory := "123"
	history := string(logMonitor.GetHistory())

	if history != expectedHistory {
		t.Errorf("Expected history: %s, got: %s", expectedHistory, history)
	}

	c1Data := string(client1Messages)
	if c1Data != expectedHistory {
		t.Errorf("Client1 expected %s, got: %s", expectedHistory, c1Data)
	}

	c2Data := string(client2Messages)
	if c2Data != expectedHistory {
		t.Errorf("Client2 expected %s, got: %s", expectedHistory, c2Data)
	}
}

func TestWrite_ImmutableBuffer(t *testing.T) {
	lm := NewWriter(io.Discard)

	msg := []byte("Hello, World!")
	lenmsg := len(msg)

	n, err := lm.Write(msg)
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	if n != lenmsg {
		t.Errorf("Expected %d bytes written but got %d", lenmsg, n)
	}

	msg[0] = 'B'

	history := lm.GetHistory()

	expected := []byte("Hello, World!")
	if !bytes.Equal(history, expected) {
		t.Errorf("Expected history to be %q, got %q", expected, history)
	}
}

func TestWrite_LogTimeFormat(t *testing.T) {
	lm := NewWriter(io.Discard)

	lm.timeFormat = time.RFC3339

	lm.Info("Hello, World!")

	history := lm.GetHistory()

	timestamp := ""
	fields := strings.Fields(string(history))
	if len(fields) > 0 {
		timestamp = fields[0]
	} else {
		t.Fatalf("Cannot extract string from history")
	}

	_, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		t.Fatalf("Cannot find timestamp: %v", err)
	}
}

func TestCircularBuffer_WrapAround(t *testing.T) {
	cb := newCircularBuffer(10)

	cb.Write([]byte("hello"))
	if got := string(cb.GetHistory()); got != "hello" {
		t.Errorf("Expected 'hello', got %q", got)
	}

	cb.Write([]byte("world"))
	if got := string(cb.GetHistory()); got != "helloworld" {
		t.Errorf("Expected 'helloworld', got %q", got)
	}

	cb.Write([]byte("12345"))
	if got := string(cb.GetHistory()); got != "world12345" {
		t.Errorf("Expected 'world12345', got %q", got)
	}

	cb.Write([]byte("abcdefghijklmnop"))
	if got := string(cb.GetHistory()); got != "ghijklmnop" {
		t.Errorf("Expected 'ghijklmnop', got %q", got)
	}
}

func TestCircularBuffer_BoundaryConditions(t *testing.T) {
	cb := newCircularBuffer(10)
	if got := cb.GetHistory(); got != nil {
		t.Errorf("Expected nil for empty buffer, got %q", got)
	}

	cb.Write([]byte("1234567890"))
	if got := string(cb.GetHistory()); got != "1234567890" {
		t.Errorf("Expected '1234567890', got %q", got)
	}

	cb = newCircularBuffer(10)
	cb.Write([]byte("12345"))
	cb.Write([]byte("67890"))
	if got := string(cb.GetHistory()); got != "1234567890" {
		t.Errorf("Expected '1234567890', got %q", got)
	}
}

func TestLogMonitor_LazyInit(t *testing.T) {
	lm := NewWriter(io.Discard)

	if lm.buffer != nil {
		t.Error("Expected buffer to be nil before first write")
	}

	if got := lm.GetHistory(); got != nil {
		t.Errorf("Expected nil history before first write, got %q", got)
	}

	lm.Write([]byte("test"))

	if lm.buffer == nil {
		t.Error("Expected buffer to be initialized after write")
	}

	if got := string(lm.GetHistory()); got != "test" {
		t.Errorf("Expected 'test', got %q", got)
	}
}

func TestLogMonitor_Clear(t *testing.T) {
	lm := NewWriter(io.Discard)

	lm.Write([]byte("hello"))
	if got := string(lm.GetHistory()); got != "hello" {
		t.Errorf("Expected 'hello', got %q", got)
	}

	lm.Clear()

	if lm.buffer != nil {
		t.Error("Expected buffer to be nil after Clear")
	}

	if got := lm.GetHistory(); got != nil {
		t.Errorf("Expected nil history after Clear, got %q", got)
	}
}

func TestLogMonitor_ClearAndReuse(t *testing.T) {
	lm := NewWriter(io.Discard)

	lm.Write([]byte("first"))
	lm.Clear()
	lm.Write([]byte("second"))

	if got := string(lm.GetHistory()); got != "second" {
		t.Errorf("Expected 'second' after clear and reuse, got %q", got)
	}
}

// TestLogMonitor_DropsWhenSubscriberBlocked verifies that a stalled subscriber
// can never block Write (the upstream process's stdout drain) and that dropped
// data is reported in-stream with a marker once delivery resumes. See #875.
func TestLogMonitor_DropsWhenSubscriberBlocked(t *testing.T) {
	lm := NewWriter(io.Discard)

	release := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var received [][]byte

	cancel := lm.OnLogData(func(data []byte) {
		// Block the first delivery, stalling the broadcaster goroutine so the
		// hand-off channel and event queue fill and subsequent writes drop.
		once.Do(func() { <-release })
		mu.Lock()
		received = append(received, append([]byte(nil), data...))
		mu.Unlock()
	})
	defer cancel()

	// Flood well past the hand-off channel (1024) + event queue (1000)
	// capacity. None of these writes may block.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 4000; i++ {
			lm.Write([]byte("x"))
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Write blocked while subscriber was stalled")
	}

	close(release)

	for range 500 {
		mu.Lock()
		found := false
		for _, d := range received {
			if strings.Contains(string(d), "bytes dropped") {
				found = true
				break
			}
		}
		mu.Unlock()
		if found {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected a 'bytes dropped' marker after resuming delivery")
}

// Subscribers that join while several writers are busy get every write exactly
// once, in the same order as the history.
func TestLogMonitor_FollowSplitsWritesExactlyOnce(t *testing.T) {
	lm := NewWriter(io.Discard)

	type follower struct {
		mu   sync.Mutex
		live []byte
		head []byte
	}
	followers := make([]*follower, 50)
	for i := range followers {
		// Every follower joins next to its own group of writers.
		var wg sync.WaitGroup
		for id := range 4 {
			wg.Go(func() {
				for n := range 4 {
					mustWrite(t, lm, fmt.Sprintf("%02d-%d-%d;", i, id, n))
				}
			})
		}
		f := &follower{}
		history, cancel := lm.Follow(func(data []byte, _ uint64) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.live = append(f.live, data...)
		})
		defer cancel()
		f.head = history
		followers[i] = f
		wg.Wait()
	}

	want := string(lm.GetHistory())
	for i, f := range followers {
		var got string
		for range 500 {
			f.mu.Lock()
			got = string(f.head) + string(f.live)
			f.mu.Unlock()
			if len(got) >= len(want) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got != want {
			t.Errorf("follower %d: got %d bytes that differ from the %d byte history", i, len(got), len(want))
		}
	}
}

func mustWrite(t *testing.T, w io.Writer, data string) {
	t.Helper()
	if _, err := io.WriteString(w, data); err != nil {
		t.Errorf("write %q: %v", data, err)
	}
}

// stallAndFlood blocks lm's publisher with a stalled subscriber and writes 4001
// bytes, more than the queues hold, so some are dropped. release lets the
// publisher continue.
func stallAndFlood(t *testing.T, lm *Monitor) (release func()) {
	t.Helper()
	stalled, resume := make(chan struct{}), make(chan struct{})
	var stall, open sync.Once
	release = func() { open.Do(func() { close(resume) }) }
	cancel := lm.OnLogData(func([]byte) {
		stall.Do(func() {
			close(stalled)
			<-resume
		})
	})
	t.Cleanup(func() {
		release()
		cancel()
	})

	mustWrite(t, lm, "x")
	select {
	case <-stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscriber did not stall")
	}
	for range 4000 {
		mustWrite(t, lm, "x")
	}
	return release
}

// Data dropped before Follow is in the returned history, so the follower must
// not see a notice for it.
func TestLogMonitor_FollowSkipsNoticeForHistory(t *testing.T) {
	lm := NewWriter(io.Discard)
	release := stallAndFlood(t, lm)

	live := make(chan string, 16)
	history, cancel := lm.Follow(func(data []byte, _ uint64) { live <- string(data) })
	defer cancel()
	if len(history) != 4001 {
		t.Errorf("history has %d bytes, want 4001", len(history))
	}

	release()
	// Wait for room, or the next write is dropped as well.
	for range 500 {
		if len(lm.broadcastCh) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mustWrite(t, lm, "AFTER")
	select {
	case got := <-live:
		if got != "AFTER" {
			t.Errorf("first live data = %q, want AFTER", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("live data missing")
	}
}

// writeUntilDropped writes until the last write was dropped and returns the
// number of bytes in lm's history. The publisher must be blocked.
func writeUntilDropped(t *testing.T, lm *Monitor) int {
	t.Helper()
	for range 5000 {
		lm.bufferMu.RLock()
		dropped := lm.dropped
		lm.bufferMu.RUnlock()
		if dropped > 0 {
			return len(lm.GetHistory())
		}
		mustWrite(t, lm, "x")
	}
	t.Fatal("no write was dropped")
	return 0
}

// followText collects the live data of a follower that joins now.
func followText(t *testing.T, lm *Monitor) (text func() string) {
	t.Helper()
	var mu sync.Mutex
	var live []byte
	_, cancel := lm.Follow(func(data []byte, _ uint64) {
		mu.Lock()
		defer mu.Unlock()
		live = append(live, data...)
	})
	t.Cleanup(cancel)
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return string(live)
	}
}

// checkGaps waits until text ends with a drop notice and tail, and checks that
// the bytes shown and the bytes reported as dropped add up to total.
func checkGaps(t *testing.T, text func() string, tail string, total int) {
	t.Helper()
	notice := regexp.MustCompile(`\n— (\d+) bytes dropped —\n`)
	end := regexp.MustCompile(`\n— \d+ bytes dropped —\n` + tail + `$`)
	var got string
	for range 500 {
		if got = text(); end.MatchString(got) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !end.MatchString(got) {
		t.Fatalf("live data does not end with a drop notice and %q: ...%q", tail, got[max(0, len(got)-60):])
	}
	sum := strings.Count(got, "x")
	for _, m := range notice.FindAllStringSubmatch(got, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}
		sum += n
	}
	if sum != total {
		t.Errorf("shown and dropped bytes add up to %d, want %d", sum, total)
	}
}

// Data dropped after Follow is not in the history, so the follower must be
// told, after the older data and without waiting for another write.
func TestLogMonitor_FollowReportsLaterDrops(t *testing.T) {
	lm := NewWriter(io.Discard)
	text := followText(t, lm)
	release := stallAndFlood(t, lm)
	total := writeUntilDropped(t, lm)
	release()
	checkGaps(t, text, "", total)
}

// A gap that began before Follow is partly in the history, so the notice must
// count only the rest.
func TestLogMonitor_FollowCountsOnlyLaterDrops(t *testing.T) {
	lm := NewWriter(io.Discard)
	release := stallAndFlood(t, lm)
	before := writeUntilDropped(t, lm)
	text := followText(t, lm)
	for range 10 {
		mustWrite(t, lm, "x")
	}
	total := writeUntilDropped(t, lm)
	release()
	checkGaps(t, text, "", total-before)
}

// A write queued behind dropped data comes right after the notice for it, not
// after older data that was still queued.
func TestLogMonitor_DropNoticeMarksTheGap(t *testing.T) {
	lm := NewWriter(io.Discard)
	text := followText(t, lm)
	release := stallAndFlood(t, lm)

	total := writeUntilDropped(t, lm)
	// Make room for one write while the publisher is still blocked.
	taken := <-lm.broadcastCh
	mustWrite(t, lm, "MID")
	release()
	checkGaps(t, text, "MID", total-len(taken.Data)-int(taken.lost))
}

// Clear drops the history but not the position, so a follower that joined
// before it still gets what is written after it.
func TestLogMonitor_FollowAcrossClear(t *testing.T) {
	lm := NewWriter(io.Discard)
	mustWrite(t, lm, "OLD")

	live := make(chan string, 4)
	history, cancel := lm.Follow(func(data []byte, _ uint64) { live <- string(data) })
	defer cancel()
	if string(history) != "OLD" {
		t.Errorf("history = %q, want OLD", history)
	}

	lm.Clear()
	later, cancelLater := lm.Follow(func([]byte, uint64) {})
	defer cancelLater()
	if len(later) != 0 {
		t.Errorf("history after Clear = %q, want none", later)
	}

	mustWrite(t, lm, "NEW")
	select {
	case got := <-live:
		if got != "NEW" {
			t.Errorf("live data = %q, want NEW", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("live data missing")
	}
}

func BenchmarkLogMonitorWrite(b *testing.B) {
	smallMsg := []byte("small message\n")
	mediumMsg := []byte(strings.Repeat("medium message content ", 10) + "\n")
	largeMsg := []byte(strings.Repeat("large message content for benchmarking ", 100) + "\n")

	b.Run("SmallWrite", func(b *testing.B) {
		lm := NewWriter(io.Discard)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lm.Write(smallMsg)
		}
	})

	b.Run("MediumWrite", func(b *testing.B) {
		lm := NewWriter(io.Discard)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lm.Write(mediumMsg)
		}
	})

	b.Run("LargeWrite", func(b *testing.B) {
		lm := NewWriter(io.Discard)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lm.Write(largeMsg)
		}
	})

	b.Run("WithSubscribers", func(b *testing.B) {
		lm := NewWriter(io.Discard)
		for i := 0; i < 5; i++ {
			lm.OnLogData(func(data []byte) {})
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lm.Write(mediumMsg)
		}
	})

	b.Run("GetHistory", func(b *testing.B) {
		lm := NewWriter(io.Discard)
		for i := 0; i < 1000; i++ {
			lm.Write(mediumMsg)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lm.GetHistory()
		}
	})
}
