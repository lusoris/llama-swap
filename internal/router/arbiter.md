# Accelerator arbiter

Status: placement and admission are wired (`arbiter.go`, `placement.go`,
`base.go`, `internal/server/arbiter.go`). `doSwap` waits for a fresh pool
reading, places the model, and gives that start the vendor visibility variable.
The arbiter reserves known footprints while starts are in flight; an
unmeasured model holds its whole device. Each placement reading counts a
reservation until that device was sampled after the load became ready. The
entry remains for older concurrent readings and leaves on release or the
same model's next placement. A cancelled accepted start keeps its reservation
until `Stop` completes and the process reports stopped.

The arbiter decides on which accelerator a model loads and when a request
for it is admitted. It treats every accelerator on the host as one pool and
decides from memory it measures at runtime. It sits beside the matrix solver
(`matrix_solver.go`) and plugs into the existing `scheduler.Swapper` seam, so
the FIFO scheduler, the single run loop and the swap goroutine stay as they
are (see `design.md`).

## Rules it holds

- One dynamic pool. Any model may load on any device that fits it. Adding,
  removing or swapping a device needs no configuration change: the latest
  `internal/perf` snapshot supplies each device's identity, vendor, and
  measured used and total memory.
- Placement comes from measured free memory only. No per-device model maps,
  no pins, no `capacity: 1`, no keep-warm, no infinite TTL. Existing upstream
  features with those shapes (`profiles.pins`, selector `pin`/`warm`) are left
  in place; the arbiter does not read them.
- A saturated device next to an idle one is a placement bug. Spread first
  (worst fit: the device with the most free memory that fits wins), evict
  only when no device fits.
- Admission waits for the physical model to report `ready`. A request for a
  model that is not loaded triggers the load and stays queued; it is never
  handed to an upstream that is still starting.
- Fail closed. A device whose memory cannot be read is absent from the pool
  (it is not "free"). A probe error refuses placement and admission with
  `ErrProbe`; the request gets that error, never a guessed placement.

## Footprint

A model's memory need is learned, not declared:

- At `ready`, the arbiter settles the reservation and reports the swap complete,
  so the waiting request can be served. The swap goroutine then records the
  measured used-memory delta on the device it chose. The footprint is keyed by model only, not by
  device, and keeps the largest delta seen. A stop during the measurement
  invalidates that delta, including a stop of the target's previous copy. So
  does another process that became ready after the baseline, or is starting
  when the reading is taken: an aborted start frees its memory before it
  reports stopped.
  The earlier recorded footprint remains. Cancellation during measurement
  records nothing and logs nothing. All router processes are checked:
  the arbiter forgets the old device when a model moves, so filtering by the
  placed device could miss a concurrent free. A later load can measure again.
- A model with no recorded footprint is placed on the device with the most
  measured free memory. Nothing else is co-placed there until a reading
  sampled after ready accounts for its memory. Known footprints are
  subtracted from each older reading's effective free memory.
- The arbiter records a footprint and reservation; eviction remains with the
  existing scheduler and matrix solver.

## Failure classes (folded from the issue 945 failover design)

Folded from commit `1f83153` on
`claude/modelchain-failure-failover-design-xem9zp`; that branch is retired.

| Class | Examples | Arbiter reaction |
|---|---|---|
| Hard, target unusable | local start failure (`doSwap` error), process not ready 503, health check timeout | load failed: clear the fence, no footprint recorded, request gets the error |
| Probe | memory read fails or is stale | `ErrProbe`, device absent, admission closed |
| Not a failure | model cold (`stopped`), `starting`, queued behind a swap, TTL or admin unload, client cancel, shutdown | queue or ignore; never counts against the model |

Cold is not failed: a stopped model is loaded by the request, and the arbiter
never probes a local model by loading it. Health of peers (circuit breaker,
half-open probe, `X-Llamaswap-Error` header) stays in the failover selector
design for upstream issue 945; it is not part of placement.

## In-process API

The package is `internal/`, so other repositories cannot import it. External
consumers can use the HTTP endpoints; the Go types below define the in-process
API and the shape of the JSON.

```go
type MemoryProbe interface {
	Devices(ctx context.Context) ([]Device, error) // unreadable device omitted
}
type ModelLoader interface {
	ModelState(model string) (process.ProcessState, bool)
	Warm(model string, done func(error))
}

func NewArbiter(probe MemoryProbe) *Arbiter
func (a *Arbiter) Pool(ctx context.Context) ([]Device, error)        // empty or error: ErrProbe
func (a *Arbiter) Place(ctx context.Context, model string) (Placement, error) // ErrProbe, ErrNoFit, ErrReserved
func (a *Arbiter) PlaceWithDevices(devs []Device, model string) (Placement, error)
func (a *Arbiter) Loaded(model, device string, usedDeltaMB int, readyAt time.Time)
func (a *Arbiter) Release(model string)
func (a *Arbiter) Admit(ctx context.Context, model string, l ModelLoader) (Verdict, error)
```

Evictions stay with the existing `scheduler.Swapper`; `Place` only picks
among devices that already have room.

HTTP surface (read and admit only):

Every response carries `"api": "arbiter/v1"`.

- `GET /api/arbiter/pool` returns `devices` (measured, fresh within three
  `performance.every` intervals) and `residents` (model states); 503 when
  nothing is measured.
- `POST /api/arbiter/admit {"model": "..."}` returns 200 `admitted`, 202
  `queued` with `position`, 503 `closed` with the reason, 404 for an unknown
  model, or 400 for an invalid body.

## Wiring

- `ErrReserved` is an `ErrNoFit` that passes: a device has the memory, but
  another start holds it. The swap then waits for later readings, at most the
  health check timeout. A model that fits on no device fails at once.
- `doSwap` asks `Place` for the device and passes `VisibilityEnv` of it to
  the process start for that one start. The model's `cmd` stays device-free.
- The run loop keeps one cancellable swap handle per model, including its
  post-ready measurement. Unload cancels and joins that goroutine before
  stopping the model. A later swap cancels and joins the old measurement
  before starting. Cancellation after placement retains the reservation
  until the process has stopped; a failed start without cancellation releases
  it.
- `VisibilityEnv` names one device for certain or fails closed with
  `ErrUnknownVendor`:
  - NVIDIA: `CUDA_VISIBLE_DEVICES=<nvidia-smi UUID>`.
  - AMD: `ROCR_VISIBLE_DEVICES=<ROCm UUID "GPU-...">`. The ROCr index is not
    used: its order is not guaranteed to match the rocm-smi card number.
  - Intel: `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1` and `ZE_AFFINITY_MASK=<ordinal>`.
    The probe ranks Intel GPUs by PCI address, and only when every Intel
    display-class PCI device on the host is in the reading. A GPU the reading
    lacks (an i915 iGPU, say) would shift the Level Zero ordinals, so then
    no Intel device gets an ordinal.
- `nvidia-smi` reports NVIDIA, `rocm-smi` reports AMD, and the xe sysfs
  collector reports Intel. LACT, D3DKMT, and the Apple collectors leave
  vendor empty; placement on those readings fails closed.
- With a matrix configured, the solver still limits which evictions are
  allowed; the arbiter picks among them by measured memory.

## Tests (planted)

- Saturated device with an idle peer: the model is placed on the idle one.
- Unloaded model: the request is `Queued`, a load is started, the request is
  admitted only after `ready`.
- Probe error: `Closed` with `ErrProbe`; no placement, no load.
- Unreadable device: absent from the pool, never chosen.
- Each test is run once against code without the fix and must fail there.
