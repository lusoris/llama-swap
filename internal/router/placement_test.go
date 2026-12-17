package router

import (
	"context"
	"errors"
	"io"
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
}

func (p *funcProbe) Devices(context.Context) ([]Device, error) {
	p.calls.Add(1)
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
	go b.doSwap(model, toStop)
	select {
	case ev := <-b.swapDoneCh:
		return ev
	case <-t.Context().Done():
		t.Fatalf("doSwap(%s) sent no SwapDone", model)
		return scheduler.SwapDone{}
	}
}

func readyFake(id string) *fakeProcess {
	f := newFakeProcess(id)
	f.autoReady = true
	return f
}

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
	assert.Positive(t, probe.calls.Load())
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
	arb := NewArbiter(&funcProbe{fn: staticPool(full)})
	arb.Loaded("m", full.ID, 8000, time.Now())
	b := newPlacementBase(t, map[string]process.Process{"m": m}, arb)

	ev := swap(t, b, "m")
	assert.ErrorIs(t, ev.Err, ErrNoFit)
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
