package logmon

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/event"
)

const DataEventID = 0x04

type DataEvent struct {
	Data []byte
}

func (e DataEvent) Type() uint32 {
	return DataEventID
}

// circularBuffer is a fixed-size circular byte buffer that overwrites
// oldest data when full. It provides O(1) writes and O(n) reads.
type circularBuffer struct {
	data []byte
	head int
	size int
}

func newCircularBuffer(capacity int) *circularBuffer {
	return &circularBuffer{
		data: make([]byte, capacity),
		head: 0,
		size: 0,
	}
}

func (cb *circularBuffer) Write(p []byte) {
	if len(p) == 0 {
		return
	}

	cap := len(cb.data)

	if len(p) >= cap {
		copy(cb.data, p[len(p)-cap:])
		cb.head = 0
		cb.size = cap
		return
	}

	firstPart := cap - cb.head
	if firstPart >= len(p) {
		copy(cb.data[cb.head:], p)
		cb.head = (cb.head + len(p)) % cap
	} else {
		copy(cb.data[cb.head:], p[:firstPart])
		copy(cb.data[:len(p)-firstPart], p[firstPart:])
		cb.head = len(p) - firstPart
	}

	cb.size += len(p)
	if cb.size > cap {
		cb.size = cap
	}
}

func (cb *circularBuffer) GetHistory() []byte {
	if cb.size == 0 {
		return nil
	}

	result := make([]byte, cb.size)
	cap := len(cb.data)

	start := (cb.head - cb.size + cap) % cap

	if start+cb.size <= cap {
		copy(result, cb.data[start:start+cb.size])
	} else {
		firstPart := cap - start
		copy(result[:firstPart], cb.data[start:])
		copy(result[firstPart:], cb.data[:cb.size-firstPart])
	}

	return result
}

type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError

	BufferSize = 100 * 1024
)

// positionedData is a DataEvent with its place in the log.
type positionedData struct {
	DataEvent
	end  uint64 // Monitor.written after Data, or after the lost bytes for a notice
	lost uint64 // bytes dropped right before Data; in a notice, the bytes it stands for
}

type Monitor struct {
	eventbus *event.Dispatcher
	mu       sync.RWMutex
	buffer   *circularBuffer
	written  uint64       // bytes ever written, not reset by Clear
	bufferMu sync.RWMutex // also keeps broadcastCh in history order

	stdout io.Writer

	// broadcastCh hands log data to a dedicated goroutine that owns the
	// (backpressuring) event bus. Write performs a non-blocking send so that
	// slow subscribers can never stall the upstream process's stdout drain.
	broadcastCh chan positionedData
	dropped     uint64 // bytes dropped and not yet reported, guarded by bufferMu

	level      Level
	prefix     string
	timeFormat string
}

func New() *Monitor {
	return NewWriter(os.Stdout)
}

func NewWriter(stdout io.Writer) *Monitor {
	m := &Monitor{
		eventbus:    event.NewDispatcherConfig(1000),
		buffer:      nil,
		stdout:      stdout,
		broadcastCh: make(chan positionedData, 1024),
		level:       LevelInfo,
		prefix:      "",
		timeFormat:  "",
	}
	go m.broadcastLoop()
	return m
}

func (w *Monitor) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}

	n, err = w.stdout.Write(p)
	if err != nil {
		return n, err
	}

	bufferCopy := make([]byte, len(p))
	copy(bufferCopy, p)

	w.bufferMu.Lock()
	defer w.bufferMu.Unlock()
	if w.buffer == nil {
		w.buffer = newCircularBuffer(BufferSize)
	}
	w.buffer.Write(p)
	w.written += uint64(len(p))

	select {
	case w.broadcastCh <- positionedData{DataEvent: DataEvent{Data: bufferCopy}, end: w.written, lost: w.dropped}:
		w.dropped = 0
	default:
		// Subscribers (e.g. the web UI log stream) can't keep up. Drop the
		// live broadcast rather than block: for the upstream monitor Write
		// runs on the process's stdout drain, so blocking here stalls
		// llama.cpp itself (issue #875). GetHistory() still has the data for
		// reconnecting clients, and the dropped bytes are reported in-stream
		// below.
		w.dropped += uint64(len(p))
	}
	return n, nil
}

func (w *Monitor) GetHistory() []byte {
	w.bufferMu.RLock()
	defer w.bufferMu.RUnlock()
	if w.buffer == nil {
		return nil
	}
	return w.buffer.GetHistory()
}

// Clear releases the buffer memory, making it eligible for GC.
// The buffer will be lazily re-allocated on the next Write.
func (w *Monitor) Clear() {
	w.bufferMu.Lock()
	w.buffer = nil
	w.bufferMu.Unlock()
}

func (w *Monitor) OnLogData(callback func(data []byte)) context.CancelFunc {
	return event.Subscribe(w.eventbus, func(e positionedData) {
		callback(e.Data)
	})
}

// Follow returns the history and subscribes callback to the data written
// after it, in one step, so no write reaches the caller twice or falls between
// the two. callback can run before Follow returns. As with OnLogData, data
// dropped for slow subscribers is replaced by a notice. lost is zero for log
// data; for a notice it is the number of bytes dropped after the history.
func (w *Monitor) Follow(callback func(data []byte, lost uint64)) (history []byte, cancel context.CancelFunc) {
	// Holding the lock keeps Write out between the two steps.
	w.bufferMu.RLock()
	defer w.bufferMu.RUnlock()
	if w.buffer != nil {
		history = w.buffer.GetHistory()
	}
	start := w.written
	cancel = event.Subscribe(w.eventbus, func(e positionedData) {
		if e.end <= start {
			return // written before Follow, published after it
		}
		// The history holds the first part of a gap that began before Follow.
		if missed := e.end - start; e.lost > missed {
			e.Data, e.lost = DropNotice(missed), missed
		}
		callback(e.Data, e.lost)
	})
	return history, cancel
}

// DropNotice is the marker that stands in a live stream for lost log data.
func DropNotice(bytes uint64) []byte {
	return fmt.Appendf(nil, "\n— %d bytes dropped —\n", bytes)
}

// takeTrailingDrops returns and resets the dropped bytes that no queued write
// will report, with the position after them.
func (w *Monitor) takeTrailingDrops() (count, end uint64) {
	w.bufferMu.Lock()
	defer w.bufferMu.Unlock()
	if len(w.broadcastCh) > 0 {
		return 0, 0
	}
	count = w.dropped
	w.dropped = 0
	return count, w.written
}

func (w *Monitor) publishNotice(lost, end uint64) {
	if lost > 0 {
		event.Publish(w.eventbus, positionedData{DataEvent: DataEvent{Data: DropNotice(lost)}, end: end, lost: lost})
	}
}

// broadcastLoop is the only place that publishes to the (backpressuring)
// event bus. If subscribers are slow it blocks here, never on Write. Dropped
// bytes are reported by an in-stream marker where the gap is.
func (w *Monitor) broadcastLoop() {
	for msg := range w.broadcastCh {
		w.publishNotice(msg.lost, msg.end-uint64(len(msg.Data)))
		msg.lost = 0 // reported
		event.Publish(w.eventbus, msg)
		w.publishNotice(w.takeTrailingDrops())
	}
}

func (w *Monitor) SetPrefix(prefix string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prefix = prefix
}

func (w *Monitor) SetLogLevel(level Level) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.level = level
}

func (w *Monitor) SetLogTimeFormat(timeFormat string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timeFormat = timeFormat
}

func (w *Monitor) formatMessage(level string, msg string) []byte {
	prefix := ""
	if w.prefix != "" {
		prefix = fmt.Sprintf("[%s] ", w.prefix)
	}
	timestamp := ""
	if w.timeFormat != "" {
		timestamp = fmt.Sprintf("%s ", time.Now().Format(w.timeFormat))
	}
	return fmt.Appendf(nil, "%s%s[%s] %s\n", timestamp, prefix, level, msg)
}

func (w *Monitor) log(level Level, msg string) {
	if level < w.level {
		return
	}
	w.Write(w.formatMessage(level.String(), msg))
}

func (w *Monitor) Debug(msg string) { w.log(LevelDebug, msg) }
func (w *Monitor) Info(msg string)  { w.log(LevelInfo, msg) }
func (w *Monitor) Warn(msg string)  { w.log(LevelWarn, msg) }
func (w *Monitor) Error(msg string) { w.log(LevelError, msg) }

func (w *Monitor) Debugf(format string, args ...any) {
	w.log(LevelDebug, fmt.Sprintf(format, args...))
}

func (w *Monitor) Infof(format string, args ...any) {
	w.log(LevelInfo, fmt.Sprintf(format, args...))
}

func (w *Monitor) Warnf(format string, args ...any) {
	w.log(LevelWarn, fmt.Sprintf(format, args...))
}

func (w *Monitor) Errorf(format string, args ...any) {
	w.log(LevelError, fmt.Sprintf(format, args...))
}

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	default:
		return "UNKNOWN"
	}
}
