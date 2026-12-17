package router

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// The arbiter treats every accelerator on the host as one pool. It places a
// model on the device with the most measured free memory that fits the
// model's learned footprint, and admits a request only once the physical
// model reports ready. It reads no per-device model map and no pin; see
// arbiter.md for the rules it holds.

var (
	// ErrProbe closes placement and admission: the pool could not be measured.
	ErrProbe = errors.New("arbiter: accelerator memory unreadable")
	// ErrNoFit means no measured device has room for the model's footprint.
	ErrNoFit = errors.New("arbiter: no device fits")
	// ErrReserved is the passing case of ErrNoFit: a device has the memory, but
	// another start holds it until that load fails or a newer reading shows it.
	ErrReserved = fmt.Errorf("%w: memory held for another start", ErrNoFit)
	// ErrUnknownModel means no local process serves the model.
	ErrUnknownModel = errors.New("arbiter: unknown model")
)

// Device is one accelerator as measured at one instant.
type Device struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	TotalMB int       `json:"total_mb"`
	FreeMB  int       `json:"free_mb"`
	Sampled time.Time `json:"sampled"`

	// The fields below let placement build the vendor's visibility variable
	// for a process; see VisibilityEnv.

	// Vendor is a perf.Vendor* value, or empty when the collector cannot tell.
	Vendor string `json:"vendor,omitempty"`
	// UUID is the collector's device UUID: the nvidia-smi UUID for NVIDIA, the
	// ROCm UUID ("GPU-...") for AMD, the PCI address for Intel.
	UUID string `json:"uuid,omitempty"`
	// Ordinal is the Level Zero device ordinal under PCI-address order, set
	// for Intel devices only and only when the probe can count every Intel
	// GPU on the host; nil means unknown.
	Ordinal *int `json:"ordinal,omitempty"`
}

// MemoryProbe measures the pool. A device whose memory cannot be read is
// omitted; an error means the whole reading is unusable.
type MemoryProbe interface {
	Devices(ctx context.Context) ([]Device, error)
}

// ModelLoader is the arbiter's view of the local processes: the state of the
// physical model, and a way to start loading it. Warm calls done once the
// load attempt ends, with its error.
type ModelLoader interface {
	ModelState(model string) (process.ProcessState, bool)
	Warm(model string, done func(error))
}

// Placement is the device chosen for a model. NeedMB is the footprint the
// choice rested on; 0 means unmeasured, and the device is fenced until the
// model's first ready.
type Placement struct {
	Model  string `json:"model"`
	Device string `json:"device"`
	NeedMB int    `json:"need_mb"`
}

// Admission is the verdict for one request.
type Admission string

const (
	Admitted Admission = "admitted" // physical model ready
	Queued   Admission = "queued"   // load triggered or in flight
	Closed   Admission = "closed"   // probe error or unknown model
)

// Verdict is an admission with the request's place in the load queue
// (1-based, only for Queued).
type Verdict struct {
	Admission Admission `json:"admission"`
	Position  int       `json:"position,omitempty"`
}

type Arbiter struct {
	probe MemoryProbe

	mu           sync.Mutex
	footprints   map[string]int // model -> largest measured footprint, MB
	reservations map[string]reservation
	queue        []string // models warming, in arrival order
}

type reservation struct {
	device  string
	needMB  int
	readyAt time.Time // zero while the start is in flight
}

func NewArbiter(probe MemoryProbe) *Arbiter {
	return &Arbiter{
		probe:        probe,
		footprints:   map[string]int{},
		reservations: map[string]reservation{},
	}
}

// Pool returns the measured devices. An empty reading is ErrProbe: nothing
// measured is never read as free memory.
func (a *Arbiter) Pool(ctx context.Context) ([]Device, error) {
	devs, err := a.probe.Devices(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrProbe, err)
	}
	if len(devs) == 0 {
		return nil, fmt.Errorf("%w: no device measured", ErrProbe)
	}
	return devs, nil
}

// Place picks the device for model: of the devices not fenced for another
// model that fit its footprint, the one with the most free memory (worst
// fit), ties broken by ID. An unmeasured model fences the device it gets.
func (a *Arbiter) Place(ctx context.Context, model string) (Placement, error) {
	devs, err := a.Pool(ctx)
	if err != nil {
		return Placement{}, err
	}
	return a.PlaceWithDevices(devs, model)
}

// PlaceWithDevices uses the exact reading selected by the caller. A settled
// reservation counts only for readings sampled before its load was ready.
// One key per model is safe: the run loop joins a cancelled attempt before
// accepting another attempt for that model.
func (a *Arbiter) PlaceWithDevices(devs []Device, model string) (Placement, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.reservations, model)
	need := a.footprints[model]
	best, held := a.pick(devs, model, need)
	if best == nil {
		cause := ErrNoFit
		if held {
			cause = ErrReserved
		}
		return Placement{}, fmt.Errorf("%w: %s needs %d MB", cause, model, need)
	}
	a.reservations[model] = reservation{device: best.ID, needMB: need}
	return Placement{Model: model, Device: best.ID, NeedMB: need}, nil
}

// pick returns the device with the most effective free memory that fits need,
// or nil. held reports that a device would fit without the reservations of
// other models. Callers hold a.mu.
func (a *Arbiter) pick(devs []Device, model string, need int) (best *Device, held bool) {
	fits := func(free int) bool { return free > 0 && free >= need }
	bestFree := 0
	for i := range devs {
		d := &devs[i]
		free, fenced := a.effectiveFree(d, model)
		if fenced || !fits(free) {
			held = held || fits(d.FreeMB)
			continue
		}
		if best == nil || free > bestFree || (free == bestFree && d.ID < best.ID) {
			best = d
			bestFree = free
		}
	}
	return best, held
}

func (a *Arbiter) effectiveFree(d *Device, model string) (int, bool) {
	free := d.FreeMB
	for m, r := range a.reservations {
		if m != model && r.device == d.ID && (r.readyAt.IsZero() || !d.Sampled.After(r.readyAt)) {
			if r.needMB == 0 {
				return 0, true
			}
			free -= r.needMB
		}
	}
	return free, false
}

// Loaded records that model reached ready on device at readyAt, using
// usedDeltaMB of its memory (0 when unmeasured). The footprint keeps the
// largest delta seen. Each reading decides whether the reservation still
// counts: another start may hold an older reading without this model's memory.
func (a *Arbiter) Loaded(model, device string, usedDeltaMB int, readyAt time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.footprints[model] = max(a.footprints[model], usedDeltaMB)
	if r, ok := a.reservations[model]; ok && r.device == device {
		r.readyAt = readyAt
		r.needMB = max(r.needMB, usedDeltaMB)
		a.reservations[model] = r
	}
}

// Release drops the reservation held for a failed load without recording a
// footprint. An unmeasured successful load keeps its reservation instead.
func (a *Arbiter) Release(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.reservations, model)
}

// Admit decides one request for model. A probe error closes admission before
// anything else; a ready model is admitted; any other state starts one
// warmup and queues the request.
func (a *Arbiter) Admit(ctx context.Context, model string, loader ModelLoader) (Verdict, error) {
	if _, err := a.Pool(ctx); err != nil {
		return Verdict{Admission: Closed}, err
	}
	state, ok := loader.ModelState(model)
	if !ok {
		return Verdict{Admission: Closed}, fmt.Errorf("%w: %s", ErrUnknownModel, model)
	}
	if state == process.StateShutdown {
		return Verdict{Admission: Closed}, fmt.Errorf("arbiter: %s is shut down", model)
	}

	a.mu.Lock()
	if state == process.StateReady {
		a.dequeue(model)
		a.mu.Unlock()
		return Verdict{Admission: Admitted}, nil
	}
	pos := slices.Index(a.queue, model) + 1
	warm := pos == 0
	if warm {
		a.queue = append(a.queue, model)
		pos = len(a.queue)
	}
	a.mu.Unlock()

	if warm {
		loader.Warm(model, func(error) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.dequeue(model)
		})
	}
	return Verdict{Admission: Queued, Position: pos}, nil
}

// dequeue removes model from the load queue. Callers hold a.mu.
func (a *Arbiter) dequeue(model string) {
	a.queue = slices.DeleteFunc(a.queue, func(m string) bool { return m == model })
}
