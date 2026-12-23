package router

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ordinal(i int) *int { return &i }

// funcProbe measures the pool through a test function; every call counts.
type funcProbe struct {
	calls atomic.Int32
	fn    func() ([]Device, error)
	ctxFn func(context.Context) ([]Device, error)
}

func (p *funcProbe) Devices(ctx context.Context) ([]Device, error) {
	p.calls.Add(1)
	if p.ctxFn != nil {
		return p.ctxFn(ctx)
	}
	return p.fn()
}

// staticPool returns devs, each freshly sampled on every call.
func staticPool(devs ...Device) func() ([]Device, error) {
	return func() ([]Device, error) {
		out := make([]Device, len(devs))
		for i, d := range devs {
			d.Sampled = time.Now()
			out[i] = d
		}
		return out, nil
	}
}

// newPlacementBase builds a baseRouter without a run loop so a test can call
// doSwap and read its SwapDone itself.
func newPlacementBase(t *testing.T, procs map[string]process.Process, arb *Arbiter) *baseRouter {
	t.Helper()
	b, err := newBaseRouter("test", config.Config{HealthCheckTimeout: 5}, procs, logmon.NewWriter(io.Discard), &stubPlanner{})
	require.NoError(t, err)
	b.placementPoll = time.Millisecond
	if arb != nil {
		b.SetPlacement(arb)
	}
	t.Cleanup(b.shutdownFn)
	return b
}

// swap runs doSwap and returns the SwapDone it sent.
func swap(t *testing.T, b *baseRouter, model string, toStop ...string) scheduler.SwapDone {
	t.Helper()
	done := make(chan struct{})
	go func() {
		b.doSwap(b.shutdownCtx, model, toStop, make(chan struct{}))
		close(done)
	}()
	var ev scheduler.SwapDone
	select {
	case ev = <-b.swapDoneCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("doSwap(%s) sent no SwapDone", model)
		return scheduler.SwapDone{}
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("doSwap(%s) did not finish measurement", model)
	}
	return ev
}

func readyFake(id string) *fakeProcess {
	f := newFakeProcess(id)
	f.autoReady = true
	return f
}

func placementRunBase(t *testing.T, procs map[string]process.Process, planner scheduler.Swapper, arb *Arbiter) *baseRouter {
	t.Helper()
	b := newTestBase(t, procs, planner)
	b.placementPoll = time.Millisecond
	b.SetPlacement(arb)
	return b
}

func serveAsync(b *baseRouter, model string) <-chan int {
	result := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		b.ServeHTTP(w, newRequest(model))
		result <- w.Code
	}()
	return result
}

func waitCode(t *testing.T, result <-chan int) int {
	t.Helper()
	select {
	case code := <-result:
		return code
	case <-time.After(2 * time.Second):
		t.Fatal("request did not finish")
		return 0
	}
}

func unloadAsync(b *baseRouter, model string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		b.Unload(time.Second, model)
		close(done)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not finish")
	}
}

func footprintOf(a *Arbiter, model string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.footprints[model]
}

type restartOrderProcess struct {
	*fakeProcess
	firstMeasurementDone <-chan struct{}
	ordered              atomic.Bool
}

func (p *restartOrderProcess) EnsureReadyWithEnv(ctx context.Context, timeout time.Duration, env []string) error {
	if p.runCalls.Load() > 0 {
		select {
		case <-p.firstMeasurementDone:
			p.ordered.Store(true)
		default:
		}
	}
	return p.fakeProcess.EnsureReadyWithEnv(ctx, timeout, env)
}

type nonStoppingProcess struct{ *fakeProcess }

func (p *nonStoppingProcess) Stop(time.Duration) error { return nil }

var (
	nvidiaA = Device{ID: "GPU-aaaa", Name: "A", Vendor: perf.VendorNVIDIA, UUID: "GPU-aaaa", TotalMB: 24000, FreeMB: 24000}
	nvidiaB = Device{ID: "GPU-bbbb", Name: "B", Vendor: perf.VendorNVIDIA, UUID: "GPU-bbbb", TotalMB: 24000, FreeMB: 24000}
)

func TestRouter_Placement_OffDoesNotPlace(t *testing.T) {
	m := readyFake("m")
	b := newPlacementBase(t, map[string]process.Process{"m": m}, nil)

	ev := swap(t, b, "m")
	require.NoError(t, ev.Err)
	assert.Equal(t, [][]string{nil}, m.consumedStartEnvs(), "no env without placement")
}

func TestRouter_Placement_On_PlacesAndSetsEnv(t *testing.T) {
	m := readyFake("m")
	probe := &funcProbe{fn: staticPool(nvidiaA)}
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(probe))

	ev := swap(t, b, "m")
	require.NoError(t, ev.Err)
	assert.Equal(t, [][]string{{"CUDA_VISIBLE_DEVICES=GPU-aaaa"}}, m.consumedStartEnvs())
	assert.GreaterOrEqual(t, probe.calls.Load(), int32(2), "one reading places the model, a later one measures it")
}

func TestRouter_Placement_ProbeErrorFailsClosed(t *testing.T) {
	m := readyFake("m")
	probe := &funcProbe{fn: func() ([]Device, error) { return nil, errors.New("no reading") }}
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(probe))

	ev := swap(t, b, "m")
	require.Error(t, ev.Err)
	assert.ErrorIs(t, ev.Err, ErrProbe)
	assert.Zero(t, m.runCalls.Load(), "process must not start")
}

func TestRouter_Placement_NoFitFailsClosed(t *testing.T) {
	m := readyFake("m")
	full := nvidiaA
	full.FreeMB = 100
	probe := &funcProbe{fn: staticPool(full)}
	arb := NewArbiter(probe)
	arb.Loaded("m", full.ID, 8000, time.Now())
	b := newPlacementBase(t, map[string]process.Process{"m": m}, arb)

	ev := swap(t, b, "m")
	assert.ErrorIs(t, ev.Err, ErrNoFit)
	assert.NotErrorIs(t, ev.Err, ErrReserved)
	assert.Equal(t, int32(1), probe.calls.Load(), "a final refusal is not retried")
	assert.Zero(t, m.runCalls.Load(), "process must not start")
}

// A saturated device listed first and an idle one second: the idle one wins.
func TestRouter_Placement_SaturatedDeviceAndIdleDevice(t *testing.T) {
	m := readyFake("m")
	busy := nvidiaA
	busy.FreeMB = 500
	arb := NewArbiter(&funcProbe{fn: staticPool(busy, nvidiaB)})
	b := newPlacementBase(t, map[string]process.Process{"m": m}, arb)

	ev := swap(t, b, "m")
	require.NoError(t, ev.Err)
	assert.Equal(t, [][]string{{"CUDA_VISIBLE_DEVICES=GPU-bbbb"}}, m.consumedStartEnvs())
}

func TestRouter_Placement_UnknownVendorFailsClosed(t *testing.T) {
	m := readyFake("m")
	d := nvidiaA
	d.Vendor = ""
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(&funcProbe{fn: staticPool(d)}))

	ev := swap(t, b, "m")
	assert.ErrorIs(t, ev.Err, ErrUnknownVendor)
	assert.Zero(t, m.runCalls.Load(), "process must not start")
}

// A failed placement releases the fence it took, so the device is not lost.
func TestRouter_Placement_FailureReleasesFence(t *testing.T) {
	m := readyFake("m")
	m.ensureErr = errors.New("boom")
	other := readyFake("other")
	arb := NewArbiter(&funcProbe{fn: staticPool(nvidiaA)})
	b := newPlacementBase(t, map[string]process.Process{"m": m, "other": other}, arb)

	require.Error(t, swap(t, b, "m").Err)
	require.NoError(t, swap(t, b, "other").Err, "device must be free for the next unmeasured model")
}

func TestRouter_Placement_KnownReservationReleasedOnStartFailure(t *testing.T) {
	m := readyFake("m")
	m.ensureErr = errors.New("start failed")
	arb := NewArbiter(&funcProbe{fn: staticPool(nvidiaA)})
	arb.Loaded("m", nvidiaA.ID, 20000, time.Now())
	arb.Loaded("other", nvidiaA.ID, 20000, time.Now())
	b := newPlacementBase(t, map[string]process.Process{"m": m}, arb)
	require.Error(t, swap(t, b, "m").Err)
	_, err := arb.Place(context.Background(), "other")
	assert.NoError(t, err, "failed start must release its reserved memory")
}

// Loaded is called with the used-memory growth measured after ready.
func TestRouter_Placement_RecordsMeasuredDelta(t *testing.T) {
	m := readyFake("m")
	var mu sync.Mutex
	free := 24000
	probe := &funcProbe{fn: func() ([]Device, error) {
		mu.Lock()
		defer mu.Unlock()
		d := nvidiaA
		d.FreeMB = free
		d.Sampled = time.Now()
		if m.State() == process.StateReady {
			d.FreeMB = free - 7000 // the model's weights landed
		}
		return []Device{d}, nil
	}}
	arb := NewArbiter(probe)
	b := newPlacementBase(t, map[string]process.Process{"m": m}, arb)

	require.NoError(t, swap(t, b, "m").Err)

	// The recorded footprint now gates placement: a device with less free
	// memory than the measured 7000 MB no longer fits.
	small := nvidiaA
	small.FreeMB = 6999
	arb2 := arb
	arb2.probe = &funcProbe{fn: staticPool(small)}
	_, err := arb2.Place(context.Background(), "m")
	assert.ErrorIs(t, err, ErrNoFit)

	roomy := nvidiaA
	roomy.FreeMB = 7000
	arb2.probe = &funcProbe{fn: staticPool(roomy)}
	p, err := arb2.Place(context.Background(), "m")
	require.NoError(t, err)
	assert.Equal(t, 7000, p.NeedMB)
}

// A reading older than the end of the evictions is not used: the swap waits
// for a newer one.
func TestRouter_Placement_WaitsForReadingAfterEviction(t *testing.T) {
	m, old := readyFake("m"), readyFake("old")
	old.setState(process.StateReady)
	var calls atomic.Int32
	probe := &funcProbe{fn: func() ([]Device, error) {
		n := calls.Add(1)
		d := nvidiaB
		d.Sampled = time.Now()
		if n == 1 || n == 3 {
			d = nvidiaA
			d.Sampled = time.Now().Add(-time.Hour)
		}
		return []Device{d}, nil
	}}
	b := newPlacementBase(t, map[string]process.Process{"m": m, "old": old}, NewArbiter(probe))

	require.NoError(t, swap(t, b, "m", "old").Err)
	assert.GreaterOrEqual(t, probe.calls.Load(), int32(2), "stale reading must be re-polled")
	assert.Equal(t, [][]string{{"CUDA_VISIBLE_DEVICES=GPU-bbbb"}}, m.consumedStartEnvs())
}

func TestRouter_Placement_MissingMeasuredDeviceIsNotFresh(t *testing.T) {
	assert.False(t, sampledAfter([]Device{nvidiaA}, time.Now().Add(-time.Second), nvidiaB.ID))
	assert.False(t, sampledAfter([]Device{nvidiaA}, time.Time{}, nvidiaB.ID))
}

func TestRouter_Placement_ReadyAfterEvictionSkipsPlacement(t *testing.T) {
	m, old := readyFake("m"), readyFake("old")
	m.setState(process.StateReady)
	old.setState(process.StateReady)
	probe := &funcProbe{fn: func() ([]Device, error) { return nil, errors.New("must not probe") }}
	b := newPlacementBase(t, map[string]process.Process{"m": m, "old": old}, NewArbiter(probe))
	require.NoError(t, swap(t, b, "m", "old").Err)
	assert.Zero(t, probe.calls.Load())
	assert.Zero(t, m.runCalls.Load())
}

type stoppedAfterState struct {
	*fakeProcess
	once sync.Once
}

func (p *stoppedAfterState) State() process.ProcessState {
	state := p.fakeProcess.State()
	if state == process.StateReady {
		p.once.Do(func() { p.setState(process.StateStopped) })
	}
	return state
}

func TestRouter_Placement_ReadyStopRaceStillPlaces(t *testing.T) {
	m := &stoppedAfterState{fakeProcess: readyFake("m")}
	m.setState(process.StateReady)
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(&funcProbe{fn: staticPool(nvidiaA)}))
	require.NoError(t, swap(t, b, "m").Err)
	assert.Equal(t, [][]string{{"CUDA_VISIBLE_DEVICES=GPU-aaaa"}}, m.consumedStartEnvs())
}

func TestRouter_Placement_ProbeErrorRetriesUntilFresh(t *testing.T) {
	m := readyFake("m")
	var calls atomic.Int32
	cause := errors.New("collector unavailable")
	probe := &funcProbe{fn: func() ([]Device, error) {
		if calls.Add(1) == 1 {
			return nil, cause
		}
		return staticPool(nvidiaA)()
	}}
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(probe))
	require.NoError(t, swap(t, b, "m").Err)
	assert.Equal(t, [][]string{{"CUDA_VISIBLE_DEVICES=GPU-aaaa"}}, m.consumedStartEnvs())
}

func TestRouter_Placement_ProbeErrorDeadlineKeepsCause(t *testing.T) {
	m := readyFake("m")
	cause := errors.New("collector unavailable")
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(&funcProbe{
		fn: func() ([]Device, error) { return nil, cause },
	}))
	b.config.HealthCheckTimeout = 1
	err := swap(t, b, "m").Err
	assert.ErrorIs(t, err, ErrProbe)
	assert.ErrorIs(t, err, cause)
	assert.Zero(t, m.runCalls.Load())
}

func TestRouter_Placement_UsesFreshPoolSnapshot(t *testing.T) {
	m := readyFake("m")
	var calls atomic.Int32
	probe := &funcProbe{fn: func() ([]Device, error) {
		if calls.Add(1) == 2 {
			return staticPool(nvidiaB)()
		}
		return staticPool(nvidiaA)()
	}}
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(probe))
	require.NoError(t, swap(t, b, "m").Err)
	assert.Equal(t, [][]string{{"CUDA_VISIBLE_DEVICES=GPU-aaaa"}}, m.consumedStartEnvs())
}

// With no fresh reading in time the swap fails closed.
func TestRouter_Placement_NeverFreshFailsClosed(t *testing.T) {
	m, old := readyFake("m"), readyFake("old")
	old.setState(process.StateReady)
	probe := &funcProbe{fn: func() ([]Device, error) {
		d := nvidiaA
		d.Sampled = time.Now().Add(-time.Hour)
		return []Device{d}, nil
	}}
	b := newPlacementBase(t, map[string]process.Process{"m": m, "old": old}, NewArbiter(probe))
	b.config.HealthCheckTimeout = 1

	ev := swap(t, b, "m", "old")
	assert.ErrorIs(t, ev.Err, ErrProbe)
	assert.Zero(t, m.runCalls.Load())
}

// The env is for one start only: a start that never happens (model already
// ready) must not leave it pending for a later one.
func TestRouter_Placement_EnvDoesNotOutliveTheSwap(t *testing.T) {
	m := readyFake("m")
	m.setState(process.StateReady)
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(&funcProbe{fn: staticPool(nvidiaA)}))

	require.NoError(t, swap(t, b, "m").Err)
	assert.Zero(t, m.runCalls.Load(), "already ready: no start")

	m.setState(process.StateStopped)
	b.SetPlacement(nil)
	require.NoError(t, swap(t, b, "m").Err)
	assert.Equal(t, [][]string{nil}, m.consumedStartEnvs(), "stale placement env leaked into a later start")
}

// startCtxProcess records whether a start request carried a deadline.
type startCtxProcess struct {
	*fakeProcess
	hadDeadline atomic.Bool
}

func (p *startCtxProcess) EnsureReadyWithEnv(ctx context.Context, timeout time.Duration, env []string) error {
	_, ok := ctx.Deadline()
	p.hadDeadline.Store(ok)
	return p.fakeProcess.EnsureReadyWithEnv(ctx, timeout, env)
}

// The process extends its start deadline while the model reports loading
// progress; placement must not put a fixed deadline on top.
func TestRouter_Placement_StartHasNoFixedDeadline(t *testing.T) {
	m := &startCtxProcess{fakeProcess: readyFake("m")}
	b := newPlacementBase(t, map[string]process.Process{"m": m}, NewArbiter(&funcProbe{fn: staticPool(nvidiaA)}))
	require.NoError(t, swap(t, b, "m").Err)
	assert.False(t, m.hadDeadline.Load())
}

func TestRouter_UnloadCancelsFreshReadingWait(t *testing.T) {
	m := readyFake("m")
	old := readyFake("old")
	old.setState(process.StateReady)
	firstProbe := make(chan struct{})
	var fresh atomic.Bool
	var once sync.Once
	probe := &funcProbe{fn: func() ([]Device, error) {
		once.Do(func() { close(firstProbe) })
		d := nvidiaA
		if fresh.Load() {
			d.Sampled = time.Now()
		} else {
			d.Sampled = time.Now().Add(-time.Hour)
		}
		return []Device{d}, nil
	}}
	arb := NewArbiter(probe)
	b := placementRunBase(t, map[string]process.Process{"m": m, "old": old},
		&stubPlanner{evict: map[string][]string{"m": {"old"}}}, arb)
	first := serveAsync(b, "m")
	waitDone(t, firstProbe)
	waitDone(t, unloadAsync(b, "m"))
	assert.Zero(t, m.runCalls.Load())
	arb.mu.Lock()
	assert.Empty(t, arb.reservations)
	arb.mu.Unlock()
	fresh.Store(true)
	assert.Equal(t, 200, waitCode(t, serveAsync(b, "m")))
	assert.Equal(t, int32(1), m.runCalls.Load())
	assert.Equal(t, int32(1), m.serveCalls.Load())
	assert.NotEqual(t, 200, waitCode(t, first))
}

func TestRouter_UnloadJoinsBlockedStart(t *testing.T) {
	m := newFakeProcess("m")
	arb := NewArbiter(&funcProbe{fn: staticPool(nvidiaA)})
	b := placementRunBase(t, map[string]process.Process{"m": m}, &stubPlanner{}, arb)
	first := serveAsync(b, "m")
	waitDone(t, m.runStarted)
	waitDone(t, unloadAsync(b, "m"))
	assert.Equal(t, process.StateStopped, m.State())
	assert.Empty(t, b.swapHandles)
	arb.mu.Lock()
	assert.Empty(t, arb.reservations)
	arb.mu.Unlock()
	assert.NotEqual(t, 200, waitCode(t, first))
}

func TestRouter_Placement_ServesBeforeFootprintReading(t *testing.T) {
	m := readyFake("m")
	entered := make(chan struct{})
	var once sync.Once
	probe := &funcProbe{fn: func() ([]Device, error) {
		d := nvidiaA
		d.Sampled = time.Now()
		if m.State() == process.StateReady {
			once.Do(func() { close(entered) })
			d.Sampled = time.Now().Add(-time.Hour)
		}
		return []Device{d}, nil
	}}
	arb := NewArbiter(probe)
	b := placementRunBase(t, map[string]process.Process{"m": m}, &stubPlanner{}, arb)
	assert.Equal(t, 200, waitCode(t, serveAsync(b, "m")))
	waitDone(t, entered)
	waitDone(t, unloadAsync(b, "m"))
	assert.Zero(t, footprintOf(arb, "m"))
}

// Memory held for a model that is still loading is a wait, not a failure.
func TestRouter_Placement_WaitsForOtherStart(t *testing.T) {
	loading, next := newFakeProcess("loading"), readyFake("next")
	polled := make(chan struct{})
	var polls atomic.Int32
	probe := &funcProbe{fn: func() ([]Device, error) {
		if loading.State() == process.StateStarting && polls.Add(1) == 3 {
			close(polled)
		}
		return staticPool(nvidiaA)()
	}}
	b := placementRunBase(t, map[string]process.Process{"loading": loading, "next": next}, &stubPlanner{}, NewArbiter(probe))
	first := serveAsync(b, "loading")
	waitDone(t, loading.runStarted)
	second := serveAsync(b, "next")
	waitDone(t, polled)
	assert.Zero(t, next.runCalls.Load(), "the device is held for the loading model")
	loading.markReady()
	assert.Equal(t, 200, waitCode(t, first))
	assert.Equal(t, 200, waitCode(t, second))
}

func TestRouter_Placement_WaitForOtherStartIsBounded(t *testing.T) {
	m := readyFake("m")
	arb := NewArbiter(&funcProbe{fn: staticPool(nvidiaA)})
	_, err := arb.Place(t.Context(), "other")
	require.NoError(t, err)
	b := newPlacementBase(t, map[string]process.Process{"m": m}, arb)
	b.config.HealthCheckTimeout = 1
	assert.ErrorIs(t, swap(t, b, "m").Err, ErrNoFit)
	assert.Zero(t, m.runCalls.Load())
}

func TestRouter_Placement_UnloadCancelsMeasurement(t *testing.T) {
	m := readyFake("m")
	entered := make(chan struct{})
	probe := &funcProbe{ctxFn: func(ctx context.Context) ([]Device, error) {
		if m.State() != process.StateReady {
			return staticPool(nvidiaA)()
		}
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	arb := NewArbiter(probe)
	b := placementRunBase(t, map[string]process.Process{"m": m}, &stubPlanner{}, arb)
	assert.Equal(t, 200, waitCode(t, serveAsync(b, "m")))
	waitDone(t, entered)
	waitDone(t, unloadAsync(b, "m"))
	assert.Empty(t, b.swapHandles)
	assert.Zero(t, footprintOf(arb, "m"))
}

func TestRouter_Placement_RestartJoinsFirstMeasurement(t *testing.T) {
	firstDone := make(chan struct{})
	m := &restartOrderProcess{fakeProcess: readyFake("m"), firstMeasurementDone: firstDone}
	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	var measured atomic.Int32
	probe := &funcProbe{ctxFn: func(ctx context.Context) ([]Device, error) {
		if m.State() != process.StateReady {
			return staticPool(nvidiaA)()
		}
		if measured.Add(1) == 1 {
			close(firstEntered)
			<-ctx.Done()
			close(firstDone)
			return nil, ctx.Err()
		}
		close(secondEntered)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	arb := NewArbiter(probe)
	b := placementRunBase(t, map[string]process.Process{"m": m}, &stubPlanner{}, arb)
	assert.Equal(t, 200, waitCode(t, serveAsync(b, "m")))
	waitDone(t, firstEntered)
	require.NoError(t, m.Stop(time.Second)) // TTL stops outside the router.
	assert.Equal(t, 200, waitCode(t, serveAsync(b, "m")))
	waitDone(t, firstDone)
	waitDone(t, secondEntered)
	assert.True(t, m.ordered.Load())
	assert.Zero(t, footprintOf(arb, "m"))
	waitDone(t, unloadAsync(b, "m"))
}

func TestRouter_Placement_ReservationHeldUntilStopCompletes(t *testing.T) {
	m := newFakeProcess("m")
	m.stopBlock = make(chan struct{})
	var release sync.Once
	finishStop := func() { release.Do(func() { close(m.stopBlock) }) }
	arb := NewArbiter(&funcProbe{fn: staticPool(nvidiaA)})
	b := placementRunBase(t, map[string]process.Process{"m": m}, &stubPlanner{}, arb)
	t.Cleanup(finishStop)
	first := serveAsync(b, "m")
	waitDone(t, m.runStarted)
	unloaded := unloadAsync(b, "m")
	waitDone(t, m.stopStarted)
	older := nvidiaA
	older.Sampled = time.Now().Add(-time.Hour)
	_, err := arb.PlaceWithDevices([]Device{older}, "other")
	assert.ErrorIs(t, err, ErrNoFit)
	finishStop()
	waitDone(t, unloaded)
	_, err = arb.PlaceWithDevices([]Device{older}, "other")
	assert.NoError(t, err)
	assert.NotEqual(t, 200, waitCode(t, first))
}

func TestRouter_Placement_ReservationKeptIfStopLeavesProcessRunning(t *testing.T) {
	m := &nonStoppingProcess{fakeProcess: newFakeProcess("m")}
	arb := NewArbiter(&funcProbe{fn: staticPool(nvidiaA)})
	b := placementRunBase(t, map[string]process.Process{"m": m}, &stubPlanner{}, arb)
	first := serveAsync(b, "m")
	waitDone(t, m.runStarted)
	waitDone(t, unloadAsync(b, "m"))
	older := nvidiaA
	older.Sampled = time.Now().Add(-time.Hour)
	_, err := arb.PlaceWithDevices([]Device{older}, "other")
	assert.ErrorIs(t, err, ErrNoFit)
	assert.NotEqual(t, 200, waitCode(t, first))
}

func TestRouter_UnloadReturnsWhileEvictionStopBlocked(t *testing.T) {
	m, old := readyFake("m"), readyFake("old")
	old.setState(process.StateReady)
	old.stopBlock = make(chan struct{})
	defer close(old.stopBlock)
	b := placementRunBase(t, map[string]process.Process{"m": m, "old": old},
		&stubPlanner{evict: map[string][]string{"m": {"old"}}}, NewArbiter(&funcProbe{fn: staticPool(nvidiaA)}))
	first := serveAsync(b, "m")
	waitDone(t, old.stopStarted)
	unloaded := make(chan struct{})
	go func() {
		b.Unload(10*time.Millisecond, "m")
		close(unloaded)
	}()
	waitDone(t, unloaded)
	assert.Equal(t, process.StateStopping, old.State(), "the eviction must still be running")
	assert.Zero(t, m.runCalls.Load())
	assert.NotEqual(t, 200, waitCode(t, first))
}

// An unload must not return while a stop begun by the cancelled swap is under
// way: the scheduler no longer protects the evicted model, and the late stop
// would hit a model it has just granted.
func TestRouter_UnloadWaitsForBegunEviction(t *testing.T) {
	m, old := readyFake("m"), readyFake("old")
	old.markReady()
	old.stopBlock = make(chan struct{})
	b := placementRunBase(t, map[string]process.Process{"m": m, "old": old},
		&stubPlanner{evict: map[string][]string{"m": {"old"}}}, NewArbiter(&funcProbe{fn: staticPool(nvidiaA)}))
	first := serveAsync(b, "m")
	waitDone(t, old.stopStarted)
	unloaded := make(chan process.ProcessState, 1)
	go func() {
		b.Unload(time.Minute, "m")
		unloaded <- old.State()
	}()
	// The waiter is released when the run loop has entered the unload.
	assert.NotEqual(t, 200, waitCode(t, first))
	close(old.stopBlock)
	select {
	case state := <-unloaded:
		assert.Equal(t, process.StateStopped, state)
	case <-time.After(10 * time.Second):
		t.Fatal("unload did not return")
	}
	assert.Equal(t, 200, waitCode(t, serveAsync(b, "old")))
	assert.Equal(t, int32(1), old.stopCalls.Load())
}

// A cancelled swap skips the evictions it has not begun.
func TestRouter_CancelledSwapBeginsNoEviction(t *testing.T) {
	old := readyFake("old")
	old.markReady()
	b := newPlacementBase(t, map[string]process.Process{"old": old}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	evicted := make(chan struct{})
	assert.False(t, b.evict(ctx, []string{"old"}, time.Second, evicted))
	waitDone(t, evicted)
	assert.Zero(t, old.stopCalls.Load())
}

func TestRouter_CancelledSwapCannotCompleteNextAttempt(t *testing.T) {
	m := newFakeProcess("m")
	b := newTestBase(t, map[string]process.Process{"m": m}, &stubPlanner{})
	first := serveAsync(b, "m")
	waitDone(t, m.runStarted)
	waitDone(t, unloadAsync(b, "m"))
	assert.Empty(t, b.swapHandles)
	m.mu.Lock()
	m.runStarted = make(chan struct{})
	m.ensureAsked = make(chan struct{})
	m.mu.Unlock()
	second := serveAsync(b, "m")
	waitDone(t, m.runStarted)
	m.markReady()
	assert.Equal(t, 200, waitCode(t, second))
	assert.NotEqual(t, 200, waitCode(t, first))
	assert.Equal(t, int32(1), m.serveCalls.Load())
	assert.Equal(t, int32(2), m.runCalls.Load())
}

func TestRouter_FootprintVoidsStopDuringLoad(t *testing.T) {
	nothing := func(_, _ *fakeProcess) {}
	stopOther := func(_, other *fakeProcess) { other.setState(process.StateStopped) }
	for _, tc := range []struct {
		name   string
		before func(m, other *fakeProcess) // before the baseline sample
		during func(m, other *fakeProcess) // after it
		prior  int
		want   int
	}{
		{"other stopped", nothing, stopOther, 0, 0},
		{"other ready since", stopOther, func(_, other *fakeProcess) { other.markReady() }, 0, 0},
		{"target ready since", nothing, func(m, _ *fakeProcess) { m.markReady() }, 0, 7000},
		{"other starting", stopOther, func(_, other *fakeProcess) { other.setState(process.StateStarting) }, 0, 0},
		{"other stopping", nothing, func(_, other *fakeProcess) { other.setState(process.StateStopping) }, 0, 0},
		{"target old copy stopped", func(m, _ *fakeProcess) { m.markReady() },
			func(m, _ *fakeProcess) { m.setState(process.StateStopped) }, 0, 0},
		{"earlier footprint kept", nothing, stopOther, 9000, 9000},
		{"stop before baseline", stopOther, nothing, 0, 7000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, other := readyFake("m"), readyFake("other")
			other.markReady()
			b := newPlacementBase(t, map[string]process.Process{"m": m, "other": other}, nil)
			tc.before(m, other)
			baseline := nvidiaA
			baseline.Sampled = clockPast(t, time.Now())
			clockPast(t, baseline.Sampled)
			tc.during(m, other)

			used := nvidiaA
			used.FreeMB -= 7000
			arb := NewArbiter(&funcProbe{fn: staticPool(used)})
			arb.Loaded("m", baseline.ID, tc.prior, time.Now())
			delta := b.measureDelta(t.Context(), arb, "m", baseline, time.Now(), time.Second)
			arb.Loaded("m", baseline.ID, delta, time.Now())
			pl, err := arb.PlaceWithDevices([]Device{nvidiaA}, "m")
			require.NoError(t, err)
			assert.Equal(t, tc.want, pl.NeedMB)
		})
	}
}

// clockPast waits until the clock reads later than ts and returns that time.
// Windows clocks can return the same time for calls close together, which
// would put a step and the baseline at one instant.
func clockPast(t *testing.T, ts time.Time) time.Time {
	t.Helper()
	for range 1000 {
		if now := time.Now(); now.After(ts) {
			return now
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("clock did not pass %v", ts)
	return ts
}

func TestRouter_VisibilityEnv(t *testing.T) {
	cases := []struct {
		name    string
		dev     Device
		want    []string
		wantErr error
	}{
		{"nvidia uses the UUID", Device{ID: "x", Vendor: perf.VendorNVIDIA, UUID: "GPU-1234"}, []string{"CUDA_VISIBLE_DEVICES=GPU-1234"}, nil},
		{"nvidia without UUID", Device{ID: "x", Vendor: perf.VendorNVIDIA}, nil, ErrUnknownVendor},
		{"amd uses a ROCm UUID", Device{ID: "x", Vendor: perf.VendorAMD, UUID: "GPU-0123456789abcdef"}, []string{"ROCR_VISIBLE_DEVICES=GPU-0123456789abcdef"}, nil},
		{"amd rocm-smi GUID is not a ROCm UUID", Device{ID: "x", Vendor: perf.VendorAMD, UUID: "12345"}, nil, ErrUnknownVendor},
		{"amd without UUID", Device{ID: "x", Vendor: perf.VendorAMD}, nil, ErrUnknownVendor},
		{"intel uses the PCI-order ordinal", Device{ID: "0000:03:00.0", Vendor: perf.VendorIntel, UUID: "0000:03:00.0", Ordinal: ordinal(1)},
			[]string{"ZE_ENABLE_PCI_ID_DEVICE_ORDER=1", "ZE_AFFINITY_MASK=1"}, nil},
		{"intel ordinal zero is valid", Device{ID: "0000:03:00.0", Vendor: perf.VendorIntel, Ordinal: ordinal(0)},
			[]string{"ZE_ENABLE_PCI_ID_DEVICE_ORDER=1", "ZE_AFFINITY_MASK=0"}, nil},
		{"intel without ordinal", Device{ID: "0000:03:00.0", Vendor: perf.VendorIntel, UUID: "0000:03:00.0"}, nil, ErrUnknownVendor},
		{"intel negative ordinal", Device{ID: "0000:03:00.0", Vendor: perf.VendorIntel, Ordinal: ordinal(-1)}, nil, ErrUnknownVendor},
		{"unknown vendor", Device{ID: "gpu0", Vendor: "", UUID: "u"}, nil, ErrUnknownVendor},
		{"other vendor", Device{ID: "gpu0", Vendor: "apple", UUID: "u"}, nil, ErrUnknownVendor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VisibilityEnv(tc.dev)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
