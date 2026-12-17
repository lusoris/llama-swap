package router

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// Placement wiring: with routing.placement on, doSwap asks the Arbiter for a
// device, starts the model with that vendor's visibility variable, and feeds
// the measured memory delta back once the model is ready. See arbiter.md.

// ErrUnknownVendor means the placed device's vendor is unknown, or its
// identity is not enough to build a visibility variable. The model is not
// started: running it unrestricted would ignore the placement.
var ErrUnknownVendor = errors.New("placement: cannot build device visibility")

// defaultPlacementPoll is how often a fresh reading is polled for.
const defaultPlacementPoll = 250 * time.Millisecond

// SetPlacement turns arbiter placement on for this router. Call it before the
// router serves requests; nil turns it off.
func (b *baseRouter) SetPlacement(a *Arbiter) {
	b.placement.Store(a)
}

// VisibilityEnv returns the KEY=VALUE entries that restrict a process to
// device d. Each vendor accepts only an identity that names one device for
// certain; anything else fails closed. Vendor facts, checked 2026-10-16:
//
//   - NVIDIA: CUDA_VISIBLE_DEVICES takes the full nvidia-smi UUID.
//   - AMD: ROCR_VISIBLE_DEVICES takes a ROCm UUID ("GPU-..."). It also takes
//     an index, but that is ROCr's enumeration order, which the rocm-smi card
//     number is not guaranteed to match, so an index is never used.
//   - Intel Level Zero: ZE_AFFINITY_MASK takes an ordinal only, so
//     ZE_ENABLE_PCI_ID_DEVICE_ORDER=1 pins the order the ordinal counts in.
func VisibilityEnv(d Device) ([]string, error) {
	switch d.Vendor {
	case perf.VendorNVIDIA:
		if d.UUID == "" {
			return nil, fmt.Errorf("%w: nvidia device %s has no UUID", ErrUnknownVendor, d.ID)
		}
		return []string{"CUDA_VISIBLE_DEVICES=" + d.UUID}, nil
	case perf.VendorAMD:
		if !strings.HasPrefix(d.UUID, "GPU-") {
			return nil, fmt.Errorf("%w: amd device %s has no ROCm UUID", ErrUnknownVendor, d.ID)
		}
		return []string{"ROCR_VISIBLE_DEVICES=" + d.UUID}, nil
	case perf.VendorIntel:
		if d.Ordinal == nil || *d.Ordinal < 0 {
			return nil, fmt.Errorf("%w: intel device %s has no known ordinal", ErrUnknownVendor, d.ID)
		}
		return []string{
			"ZE_ENABLE_PCI_ID_DEVICE_ORDER=1",
			"ZE_AFFINITY_MASK=" + strconv.Itoa(*d.Ordinal),
		}, nil
	default:
		return nil, fmt.Errorf("%w: device %s has vendor %q", ErrUnknownVendor, d.ID, d.Vendor)
	}
}

type placementMeasurement struct {
	arb     *Arbiter
	dev     Device
	readyAt time.Time
}

// placedStart places modelID and starts it on the placed device. The caller
// measures after reporting ready. stoppedAt is when the evictions finished,
// or zero when there were none: placement and the baseline then rest on a
// reading taken after it.
func (b *baseRouter) placedStart(parent context.Context, arb *Arbiter, modelID string, timeout time.Duration, stoppedAt time.Time) (*placementMeasurement, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if b.processes[modelID].State() == process.StateReady {
		// WaitReady cannot start a process. A concurrent stop may invalidate
		// the snapshot; in that case continue through placement.
		waitCtx, stopWaiting := context.WithTimeout(ctx, defaultPlacementPoll)
		err := b.processes[modelID].WaitReady(waitCtx)
		stopWaiting()
		if err == nil && b.processes[modelID].State() == process.StateReady {
			return nil, nil
		}
	}

	devs, pl, err := b.placeWhenFree(ctx, arb, modelID, stoppedAt)
	if err != nil {
		return nil, fmt.Errorf("placing %s: %w", modelID, err)
	}
	dev, env, err := placedDevice(devs, pl)
	if err != nil {
		arb.Release(modelID)
		return nil, fmt.Errorf("placing %s: %w", modelID, err)
	}
	b.logger.Infof("%s: placing %s on %s (%s)", b.name, modelID, dev.ID, dev.Name)

	// parent, not ctx: the process extends its own start deadline while the
	// model reports loading progress, so a fixed one must not cut it off.
	err = b.ensureReady(parent, modelID, timeout, env)
	if err != nil {
		// A cancelled accepted start can still own device memory until Stop.
		if parent.Err() == nil {
			arb.Release(modelID)
		}
		return nil, err
	}
	readyAt := time.Now()
	if err := parent.Err(); err != nil {
		return nil, err
	}
	arb.Loaded(modelID, dev.ID, 0, readyAt)
	return &placementMeasurement{arb: arb, dev: dev, readyAt: readyAt}, nil
}

// placeWhenFree places modelID on a reading taken after stoppedAt. While
// another start holds the memory it needs, it tries again with later readings
// until ctx ends. Any other refusal is final.
func (b *baseRouter) placeWhenFree(ctx context.Context, arb *Arbiter, modelID string, stoppedAt time.Time) ([]Device, Placement, error) {
	poll, limit := b.pollBudget(ctx)
	err := error(ErrReserved)
	for i := 0; i < limit; i++ {
		devs, probeErr := b.freshPool(ctx, arb, stoppedAt, "")
		if probeErr != nil {
			return nil, Placement{}, probeErr
		}
		var pl Placement
		pl, err = arb.PlaceWithDevices(devs, modelID)
		if !errors.Is(err, ErrReserved) {
			return devs, pl, err
		}
		select {
		case <-ctx.Done():
			return nil, Placement{}, err
		case <-time.After(poll):
		}
	}
	return nil, Placement{}, err
}

// pollBudget returns the wait between readings and how many fit before ctx's
// deadline; without a deadline that is one.
func (b *baseRouter) pollBudget(ctx context.Context) (time.Duration, int) {
	poll := b.placementPoll
	if poll <= 0 {
		poll = defaultPlacementPoll
	}
	limit := 1
	if dl, ok := ctx.Deadline(); ok {
		limit += int(time.Until(dl)/poll) + 1
	}
	return poll, limit
}

// placedDevice finds the placed device in the reading and builds its env.
func placedDevice(devs []Device, pl Placement) (Device, []string, error) {
	for _, d := range devs {
		if d.ID != pl.Device {
			continue
		}
		env, err := VisibilityEnv(d)
		return d, env, err
	}
	return Device{}, nil, fmt.Errorf("%w: device %s left the pool", ErrProbe, pl.Device)
}

// measureDelta returns how much memory on dev grew since the baseline, read
// from a sample taken after the model was ready. A reading that cannot be
// taken is logged and counts as 0 (unmeasured), never as a guess.
func (b *baseRouter) measureDelta(parent context.Context, arb *Arbiter, modelID string, dev Device, readyAt time.Time, timeout time.Duration) int {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	devs, err := b.freshPool(ctx, arb, readyAt, dev.ID)
	if parent.Err() != nil {
		return 0
	}
	if err != nil {
		b.logger.Warnf("%s: footprint of a model on %s not measured: %v", b.name, dev.ID, err)
		return 0
	}
	if b.unsettledSince(modelID, dev.Sampled) {
		b.logger.Infof("%s: footprint on %s unmeasured: another start or a stop overlapped the load", b.name, dev.ID)
		return 0
	}
	for _, d := range devs {
		if d.ID == dev.ID {
			return max(0, (d.TotalMB-d.FreeMB)-(dev.TotalMB-dev.FreeMB))
		}
	}
	b.logger.Warnf("%s: footprint not measured: %s left the pool", b.name, dev.ID)
	return 0
}

// unsettledSince reports whether a process may have freed or taken device
// memory since the baseline sample, apart from the load of target itself. Only
// processes that were ready, or stopped, before the baseline are settled.
// Starting is not: a start that fails or is aborted frees its memory before it
// reports stopped. The stop of target's previous copy counts, because an older
// baseline can include it. Device filtering would miss a move because the
// arbiter forgets the old device. A later load can measure again.
func (b *baseRouter) unsettledSince(target string, baseline time.Time) bool {
	since := func(t time.Time) bool { return !t.IsZero() && !t.Before(baseline) }
	for id, p := range b.processes {
		st := p.Status()
		settled := st.State == process.StateReady || st.State == process.StateStopped
		if !settled || since(st.StoppedAt) || (id != target && since(st.ReadySince)) {
			return true
		}
	}
	return false
}

// freshPool reads the pool until the devices named by only (all when empty)
// were sampled after notBefore; a zero notBefore takes the first reading. The
// wait is bounded by ctx and by a poll count derived from it.
func (b *baseRouter) freshPool(ctx context.Context, arb *Arbiter, notBefore time.Time, only string) ([]Device, error) {
	poll, limit := b.pollBudget(ctx)
	var lastProbe error
	for i := 0; i < limit; i++ {
		devs, err := arb.Pool(ctx)
		if err != nil {
			if !errors.Is(err, ErrProbe) {
				return nil, err
			}
			lastProbe = err
		} else if sampledAfter(devs, notBefore, only) {
			return devs, nil
		}
		if i == limit-1 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, freshPoolError(notBefore, lastProbe, ctx.Err())
		case <-time.After(poll):
		}
	}
	return nil, freshPoolError(notBefore, lastProbe, ctx.Err())
}

func freshPoolError(notBefore time.Time, probeErr, ctxErr error) error {
	if probeErr != nil {
		return fmt.Errorf("%w: no fresh reading after %s: %w", ErrProbe, notBefore.Format(time.TimeOnly), errors.Join(probeErr, ctxErr))
	}
	if ctxErr != nil {
		return fmt.Errorf("%w: no reading after %s: %w", ErrProbe, notBefore.Format(time.TimeOnly), ctxErr)
	}
	return fmt.Errorf("%w: no reading after %s", ErrProbe, notBefore.Format(time.TimeOnly))
}

// sampledAfter reports whether the device named by only, or every device when
// only is empty, was sampled after t. A zero t is always satisfied.
func sampledAfter(devs []Device, t time.Time, only string) bool {
	found := only == "" && len(devs) > 0
	for _, d := range devs {
		if only != "" && d.ID != only {
			continue
		}
		found = true
		if !t.IsZero() && !d.Sampled.After(t) {
			return false
		}
	}
	return found
}
