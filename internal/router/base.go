package router

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

type shutdownReq struct {
	timeout time.Duration
	respond chan error
}

type unloadReq struct {
	targets []string
	timeout time.Duration
	respond chan struct{}
}

// swapHandle lets the run loop end a swap. done closes when the swap goroutine
// has returned, evicted when the last process it was stopping has stopped;
// after a cancel that can be later.
type swapHandle struct {
	cancel  context.CancelFunc
	done    chan struct{}
	evicted chan struct{}
}

// baseRouter owns the channels, run-loop, and process machinery shared by every
// concrete router. Concrete routers embed *baseRouter and supply a
// scheduler.Swapper describing how eviction sets are decided. baseRouter
// implements scheduler.Effects so the scheduler can call back for side-effects.
type baseRouter struct {
	name      string
	config    config.Config
	processes map[string]process.Process
	logger    *logmon.Monitor
	schedule  scheduler.Scheduler
	// swapHandles is owned by run(). A later swap joins the old measurement.
	swapHandles map[string]swapHandle

	// shutdownCtx governs the request machinery: cancelling it tells grant()
	// and ServeHTTP to stop granting and reject callers. It is deliberately
	// separate from procCtx — see procCtx below.
	shutdownCtx  context.Context
	shutdownFn   context.CancelFunc
	shuttingDown atomic.Bool

	// procCtx is the parent context for every managed process and governs
	// process lifetime only. handleShutdown stops processes gracefully via
	// Stop() and cancels procCtx afterwards, so teardown is never a context
	// cancel racing the graceful path (which collapsed the grace to 100ms and
	// let the caller return before children were reaped — see process run loop).
	procCtx    context.Context
	procCancel context.CancelFunc

	handlerCh   chan scheduler.HandlerReq
	cancelCh    chan scheduler.HandlerReq
	shutdownCh  chan shutdownReq
	unloadCh    chan unloadReq
	swapDoneCh  chan scheduler.SwapDone
	serveDoneCh chan scheduler.ServeDoneEvent

	runDone chan struct{}

	// placement, when set, makes doSwap place each model through the arbiter
	// (routing.placement). Nil leaves doSwap unchanged.
	placement atomic.Pointer[Arbiter]
	// placementPoll is the wait between readings while placement waits for a
	// fresh sample; zero means defaultPlacementPoll. Tests shorten it.
	placementPoll time.Duration

	// testProcessed, when non-nil, receives one event after each handlerReq
	// or swapDone has been fully processed by run(). Tests use it to wait
	// for run() to reach a deterministic state without sleeping. serveDone
	// events are intentionally NOT signalled here so test event counts
	// remain stable.
	testProcessed chan struct{}
}

func newBaseRouter(
	name string,
	conf config.Config,
	processes map[string]process.Process,
	logger *logmon.Monitor,
	planner scheduler.Swapper,
) (*baseRouter, error) {
	shutdownCtx, shutdownFn := context.WithCancel(context.Background())
	procCtx, procCancel := context.WithCancel(context.Background())
	b := &baseRouter{
		name:        name,
		config:      conf,
		processes:   processes,
		swapHandles: make(map[string]swapHandle, len(processes)),
		logger:      logger,
		shutdownCtx: shutdownCtx,
		shutdownFn:  shutdownFn,
		procCtx:     procCtx,
		procCancel:  procCancel,
		handlerCh:   make(chan scheduler.HandlerReq),
		cancelCh:    make(chan scheduler.HandlerReq),
		shutdownCh:  make(chan shutdownReq),
		unloadCh:    make(chan unloadReq),
		swapDoneCh:  make(chan scheduler.SwapDone),
		serveDoneCh: make(chan scheduler.ServeDoneEvent),
		runDone:     make(chan struct{}),
	}
	sched, err := scheduler.New(conf, name, logger, planner, b)
	if err != nil {
		return nil, err
	}
	b.schedule = sched
	return b, nil
}

func (b *baseRouter) notifyProcessed() {
	if b.testProcessed != nil {
		b.testProcessed <- struct{}{}
	}
}

func (b *baseRouter) run() {
	defer close(b.runDone)

	// The loop ends only through the shutdown case below.
	for running := true; running; {
		select {
		case req := <-b.shutdownCh:
			b.handleShutdown(req)
			running = false

		case req := <-b.handlerCh:
			b.schedule.OnRequest(req)
			b.notifyProcessed()

		case req := <-b.cancelCh:
			b.schedule.OnCancel(req)
			b.notifyProcessed()

		case req := <-b.unloadCh:
			b.schedule.OnUnload(req.targets, req.timeout)
			close(req.respond)
			b.notifyProcessed()

		case ev := <-b.swapDoneCh:
			b.schedule.OnSwapDone(ev)
			b.notifyProcessed()

		case ev := <-b.serveDoneCh:
			b.schedule.OnServeDone(ev)
		}
	}
}

// grant sends a response back to the caller of ServeHTTP and tells us
// whether the caller was still there to receive it.
//
// Each ServeHTTP creates a fresh, UNBUFFERED respond channel and parks in
// a select waiting on it. "Unbuffered" is the important word: a send only
// completes when the other side is actively receiving. So if this send
// succeeds, we know for a fact the caller picked up the response and will
// act on it. If the caller has already given up (its request context was
// cancelled, e.g. the HTTP client disconnected) or the router is shutting
// down, the send never lands, one of the other select cases fires, and we
// report back that the grant did NOT happen.
//
// That distinction matters for in-flight bookkeeping — see GrantServe.
func (b *baseRouter) grant(req scheduler.HandlerReq, resp scheduler.HandlerResp) bool {
	select {
	case req.Respond <- resp:
		return true
	case <-req.Ctx.Done():
		return false
	case <-b.shutdownCtx.Done():
		return false
	}
}

// ModelState implements scheduler.Effects.
func (b *baseRouter) ModelState(modelID string) (process.ProcessState, bool) {
	p, ok := b.processes[modelID]
	if !ok {
		var zero process.ProcessState
		return zero, false
	}
	return p.State(), true
}

// StartSwap implements scheduler.Effects, launching the swap goroutine.
func (b *baseRouter) StartSwap(modelID string, evict []string) {
	if old, ok := b.swapHandles[modelID]; ok {
		// A second swap starts only after the first SwapDone or its unload.
		// The old goroutine can only be measuring; cancellation ends that
		// measurement without a send to the run loop, so joining is safe.
		old.cancel()
		<-old.done
	}
	ctx, cancel := context.WithCancel(b.shutdownCtx)
	h := swapHandle{cancel: cancel, done: make(chan struct{}), evicted: make(chan struct{})}
	b.swapHandles[modelID] = h
	go func() {
		defer close(h.done)
		defer cancel()
		b.doSwap(ctx, modelID, evict, h.evicted)
	}()
}

// GrantError implements scheduler.Effects.
func (b *baseRouter) GrantError(req scheduler.HandlerReq, err error) {
	b.grant(req, scheduler.HandlerResp{Err: err})
}

// GrantServe implements scheduler.Effects. It hands the caller a wrapped
// p.ServeHTTP (via trackedServe) so the run loop hears about the request
// finishing, and reports whether the caller received it. The scheduler bumps
// its in-flight count only on a true return: if grant() returns false the
// caller already walked away and trackedServe will never run, so no matching
// decrement will ever arrive — incrementing would strand the counter at >0 and
// the router would never again be willing to evict this model.
func (b *baseRouter) GrantServe(req scheduler.HandlerReq, modelID string) bool {
	p := b.processes[modelID]
	return b.grant(req, scheduler.HandlerResp{HandleFunc: b.trackedServe(modelID, p)})
}

// joinSwaps cancels the swaps of the named models and waits until each has
// ended. It also waits for the evictions they started, because the scheduler
// protects an evicted model only while the swap is active: a stop that arrives
// later would hit a model it has just granted. That wait ends after timeout.
// By then the process is inside its stop, and a new start queues behind it.
// Only the run loop may call it: it owns swapHandles.
func (b *baseRouter) joinSwaps(timeout time.Duration, ids []string) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var evictions []chan struct{}
	for _, id := range ids {
		if h, ok := b.swapHandles[id]; ok {
			h.cancel()
		}
	}
	for _, id := range ids {
		if h, ok := b.swapHandles[id]; ok {
			<-h.done
			evictions = append(evictions, h.evicted)
			delete(b.swapHandles, id)
		}
	}
	for _, evicted := range evictions {
		select {
		case <-evicted:
		case <-deadline.C:
			return
		}
	}
}

// StopProcesses ends the swaps of the named models, then stops the processes
// in parallel. A model's memory reservation goes only once its process has
// stopped: until then the process may still hold that memory.
func (b *baseRouter) StopProcesses(timeout time.Duration, ids []string) {
	b.joinSwaps(timeout, ids)
	var wg sync.WaitGroup
	for _, id := range ids {
		p, ok := b.processes[id]
		if !ok {
			continue
		}
		wg.Add(1)
		go func(id string, p process.Process) {
			defer wg.Done()
			if err := p.Stop(timeout); err != nil {
				b.logger.Warnf("%s: stopping %s failed: %v", b.name, id, err)
			}
			if arb := b.placement.Load(); arb != nil && p.State() == process.StateStopped {
				arb.Release(id)
			}
		}(id, p)
	}
	wg.Wait()
}

// trackedServe is the wrapper that closes the loop on in-flight tracking.
// It runs p.ServeHTTP normally; the only added behaviour is a deferred
// send on serveDoneCh after the handler returns. That send is what tells
// the run loop "this model now has one fewer request in flight — go look
// at the queue again, you may be able to start a swap you previously had
// to defer."
//
// The select on shutdownCtx.Done() is a release valve: if the router is
// already shutting down, nobody is reading serveDoneCh, so we drop the
// notification rather than blocking the HTTP goroutine forever.
func (b *baseRouter) trackedServe(modelID string, p process.Process) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			select {
			case b.serveDoneCh <- scheduler.ServeDoneEvent{ModelID: modelID}:
			case <-b.shutdownCtx.Done():
			}
		}()
		p.ServeHTTP(w, r)
	}
}

// evict stops the named processes in parallel and closes done once all have
// stopped. It reports false as soon as ctx is cancelled: a stop not yet begun
// is skipped, the others finish on their own.
func (b *baseRouter) evict(ctx context.Context, toStop []string, timeout time.Duration, done chan<- struct{}) bool {
	var wg sync.WaitGroup
	for _, mID := range toStop {
		wg.Add(1)
		go func(p process.Process, id string) {
			defer wg.Done()
			if ctx.Err() != nil {
				return
			}
			if err := p.Stop(timeout); err != nil && ctx.Err() == nil {
				b.logger.Warnf("%s: stopping %s failed: %v", b.name, id, err)
			}
		}(b.processes[mID], mID)
	}
	stopped := make(chan struct{})
	go func() {
		wg.Wait()
		close(stopped)
		close(done)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
	}
	return ctx.Err() == nil
}

// doSwap evicts toStop, starts modelID and reports ready before measuring.
// Cancellation before ready prevents SwapDone; after ready it ends measurement.
func (b *baseRouter) doSwap(ctx context.Context, modelID string, toStop []string, evicted chan<- struct{}) {
	timeout := b.healthCheckTimeout()
	if !b.evict(ctx, toStop, timeout, evicted) {
		return
	}

	var err error
	var measurement *placementMeasurement
	if arb := b.placement.Load(); arb != nil {
		var stoppedAt time.Time
		if len(toStop) > 0 {
			stoppedAt = time.Now()
		}
		measurement, err = b.placedStart(ctx, arb, modelID, timeout, stoppedAt)
	} else {
		err = b.ensureReady(ctx, modelID, timeout, nil)
	}

	// The run loop is the only receiver, and it sits in StopProcesses while it
	// joins a cancelled attempt: such an attempt always leaves through ctx and
	// never reports into a later swap of the same model.
	select {
	case b.swapDoneCh <- scheduler.SwapDone{ModelID: modelID, Err: err}:
	case <-ctx.Done():
		return
	}
	if err != nil || measurement == nil || ctx.Err() != nil {
		return
	}
	delta := b.measureDelta(ctx, measurement.arb, modelID, measurement.dev, measurement.readyAt, timeout)
	if ctx.Err() == nil {
		measurement.arb.Loaded(modelID, measurement.dev.ID, delta, measurement.readyAt)
	}
}

// ensureReady starts modelID and waits for it to be ready.
//
// EnsureReady rather than a State() check followed by Run: the router must
// not assume anything about the process. Deciding out here means acting on
// a snapshot that the process's own run loop can invalidate at any moment —
// a TTL unload landing in that window used to leave the swap waiting on a
// process nobody was ever going to start (issue #946). EnsureReady makes
// the same decision inside the process, where the state is owned.
func (b *baseRouter) ensureReady(ctx context.Context, modelID string, timeout time.Duration, env []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := b.processes[modelID].EnsureReadyWithEnv(ctx, timeout, env)
	if err != nil && ctx.Err() == nil {
		// Quiet during shutdown and unload: a cancelled swap fails there, and
		// that is expected rather than worth a warning per model.
		b.logger.Warnf("%s: starting %s failed: %v", b.name, modelID, err)
	}
	return err
}

func (b *baseRouter) handleShutdown(req shutdownReq) {
	shutdownErr := fmt.Errorf("%s is shutting down", b.name)

	// Cancel shutdownCtx first so any waiter that is currently parked on
	// its respond channel can exit via its own shutdownCtx.Done() branch.
	// The OnShutdown grants below then either land (waiter happened to receive
	// before noticing shutdown) or fall through immediately via grant's
	// shutdownCtx case — either way the waiter sees a non-OK response.
	// This does NOT touch processes: their lifetime is procCtx, cancelled
	// only after the graceful Stop() calls below have reaped them.
	b.shutdownFn()

	b.schedule.OnShutdown(shutdownErr)

	stopTimeout := req.timeout
	if stopTimeout <= 0 {
		stopTimeout = b.healthCheckTimeout()
	}

	var wg sync.WaitGroup
	for i, p := range b.processes {
		wg.Add(1)
		go func(id string, p process.Process) {
			defer wg.Done()
			if err := p.Stop(stopTimeout); err != nil {
				b.logger.Warnf("%s failed to stop process %s: %v", b.name, id, err)
			}
		}(i, p)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	if req.timeout > 0 {
		select {
		case <-done:
		case <-time.After(req.timeout):
			<-done
		}
	} else {
		<-done
	}

	// Every process is stopped (children reaped via Stop()). Cancel procCtx so
	// the process run-loop goroutines exit; they are already StateStopped, so
	// this is a clean no-op kill rather than a forced teardown.
	b.procCancel()

	req.respond <- nil
}

func (b *baseRouter) healthCheckTimeout() time.Duration {
	t := time.Duration(b.config.HealthCheckTimeout) * time.Second
	if t <= 0 {
		return 30 * time.Second
	}
	return t
}

// unloadTimeout returns the graceful stop timeout for a model. Config parsing
// guarantees both the global and per-model unloadTimeout are populated (a zero
// model value is rewritten to the global default on parse), so no zero handling
// is needed here.
func (b *baseRouter) unloadTimeout(modelID string) time.Duration {
	if mc, ok := b.config.Models[modelID]; ok {
		return time.Duration(mc.UnloadTimeout) * time.Second
	}
	return time.Duration(b.config.UnloadTimeout) * time.Second
}

func (b *baseRouter) Handles(model string) bool {
	_, ok := b.processes[model]
	return ok
}

func (b *baseRouter) ProcessLogger(modelID string) (*logmon.Monitor, bool) {
	if p, ok := b.processes[modelID]; ok {
		return p.Logger(), true
	}
	return nil, false
}

// RunningModels returns the current state of every process that is not stopped
// or shut down. The processes map keys are fixed at construction and State()
// is a snapshot, so this is safe to call without the run loop.
func (b *baseRouter) RunningModels() map[string]process.ProcessState {
	running := make(map[string]process.ProcessState)
	for id, st := range b.RunningStatus() {
		running[id] = st.State
	}
	return running
}

// RunningStatus returns the status snapshot of every process that is not
// stopped or shut down.
func (b *baseRouter) RunningStatus() map[string]process.Status {
	running := make(map[string]process.Status)
	for id, p := range b.processes {
		st := p.Status()
		if st.State == process.StateStopped || st.State == process.StateShutdown {
			continue
		}
		running[id] = st
	}
	return running
}

// Unload stops the named models, or every running model when none are named.
// It blocks until each targeted process has stopped.
//
// The request is funneled through the run loop so eviction is coordinated
// with the rest of the router's state: pending swap waiters for an
// unloaded model are released with an error, queued requests for unloaded
// models are dropped, and any deferred swaps that were waiting on those
// models become eligible to start.
//
// In-flight requests being served by an unloaded process are not waited
// for — Stop kills the upstream, those callers see whatever error the
// reverse proxy surfaces and may retry. Their trackedServe defers fire
// normally and decrement inFlight as the dying handlers return.
//
// A timeout <= 0 unloads each targeted model with its configured
// unloadTimeout: targets sharing a timeout are stopped in parallel within one
// unload request, and the requests are processed smallest timeout first. The
// requests are sequential, so a hung stop on a large model (long timeouts
// usually mean multi-node unloads) cannot delay reclaiming the quick ones
// queued behind it. A positive timeout overrides the configured values and
// stops every target with that timeout.
func (b *baseRouter) Unload(timeout time.Duration, models ...string) {
	targets := models
	if len(targets) == 0 {
		targets = make([]string, 0, len(b.processes))
		for id := range b.processes {
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		return
	}

	if timeout > 0 {
		b.sendUnload(targets, timeout)
		return
	}
	buckets := make(map[time.Duration][]string)
	for _, id := range targets {
		t := b.unloadTimeout(id)
		buckets[t] = append(buckets[t], id)
	}
	timeouts := make([]time.Duration, 0, len(buckets))
	for t := range buckets {
		timeouts = append(timeouts, t)
	}
	sort.Slice(timeouts, func(i, j int) bool { return timeouts[i] < timeouts[j] })
	for _, t := range timeouts {
		b.sendUnload(buckets[t], t)
	}
}

// sendUnload funnels one unload request through the run loop and blocks until
// the scheduler has stopped the targeted processes.
func (b *baseRouter) sendUnload(targets []string, timeout time.Duration) {
	req := unloadReq{targets: targets, timeout: timeout, respond: make(chan struct{})}
	select {
	case b.unloadCh <- req:
	case <-b.runDone:
		return
	}
	<-req.respond
}

func (b *baseRouter) Shutdown(timeout time.Duration) error {
	if !b.shuttingDown.CompareAndSwap(false, true) {
		return fmt.Errorf("%s shutdown already in progress", b.name)
	}
	req := shutdownReq{timeout: timeout, respond: make(chan error, 1)}
	select {
	case b.shutdownCh <- req:
	case <-b.runDone:
		return nil
	}
	return <-req.respond
}

func (b *baseRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if b.shuttingDown.Load() {
		swaputil.SendError(w, req, fmt.Errorf("%s is shutting down", b.name))
		return
	}

	data, err := swaputil.FetchContext(req, b.config)
	if err != nil {
		swaputil.SendError(w, req, err)
		return
	}

	// Ignored websocket connections are deliberately kept outside the
	// scheduler: they cannot start or queue a model, consume concurrency, or
	// prevent another request from swapping the process out. A process may stop
	// immediately after this readiness check; dropping that websocket is the
	// intended tradeoff of opting out of lifecycle tracking.
	if swaputil.ShouldIgnoreWebsocket(req, b.config) {
		b.serveIgnoredWebsocket(w, req, data.ModelID)
		return
	}

	hr := scheduler.HandlerReq{
		Model: data.ModelID,
		Ctx:   req.Context(),
		// Unbuffered: a successful send on Respond proves the waiter is
		// alive and consuming. grant() relies on this to avoid handing a
		// handleFunc to a cancelled waiter and leaking the inFlight count.
		Admit:      make(chan error, 1),
		Respond:    make(chan scheduler.HandlerResp),
		PositionCh: make(chan int, 1),
	}

	if !b.submitRequest(w, req, hr) {
		return
	}
	if !b.awaitAdmission(w, req, hr) {
		return
	}

	ls := b.startLoading(w, req, data, hr)
	resp, ok := b.awaitResponse(w, req, hr, ls)
	if !ok {
		return
	}

	if resp.Err != nil {
		ls.reportError(w, req, resp.Err)
		return
	}
	resp.HandleFunc(w, req)
}

// serveIgnoredWebsocket proxies an ignored websocket straight to its ready
// process, outside the scheduler.
func (b *baseRouter) serveIgnoredWebsocket(w http.ResponseWriter, req *http.Request, modelID string) {
	p, ok := b.processes[modelID]
	if !ok {
		swaputil.SendError(w, req, scheduler.ErrModelNotFound)
		return
	}
	if p.State() != process.StateReady {
		swaputil.SendResponse(w, req, http.StatusConflict,
			fmt.Sprintf("model %s is not loaded; ignored websocket requests cannot start it", modelID))
		return
	}
	p.ServeHTTP(w, req)
}

// submitRequest hands hr to the run loop. It reports false when ServeHTTP must
// return: the client left or the router is shutting down.
func (b *baseRouter) submitRequest(w http.ResponseWriter, req *http.Request, hr scheduler.HandlerReq) bool {
	select {
	case b.handlerCh <- hr:
		return true
	case <-req.Context().Done():
		return false
	case <-b.shutdownCtx.Done():
		swaputil.SendError(w, req, fmt.Errorf("%s is shutting down", b.name))
		return false
	}
}

// awaitAdmission waits for the scheduler's admission verdict on hr. It reports
// false when ServeHTTP must return: the client left, the router is shutting
// down, or admission was refused.
func (b *baseRouter) awaitAdmission(w http.ResponseWriter, req *http.Request, hr scheduler.HandlerReq) bool {
	var admissionErr error
	select {
	case admissionErr = <-hr.Admit:
	case <-req.Context().Done():
		select {
		case b.cancelCh <- hr:
		case <-b.shutdownCtx.Done():
		}
		return false
	case <-b.shutdownCtx.Done():
		swaputil.SendError(w, req, fmt.Errorf("%s is shutting down", b.name))
		return false
	}
	if admissionErr != nil {
		swaputil.SendError(w, req, admissionErr)
		return false
	}
	return true
}

// loadStream is the optional "loading" SSE stream shown to a streaming client
// while its model swaps in. The zero lw (nil) is the no-stream case.
type loadStream struct {
	lw     *loadingWriter
	cancel context.CancelFunc
}

// startLoading starts the loading stream when the request asks for it and the
// model is not ready yet.
func (b *baseRouter) startLoading(w http.ResponseWriter, req *http.Request, data swaputil.ReqContextData, hr scheduler.HandlerReq) *loadStream {
	isModelReady := false
	if p, ok := b.processes[data.ModelID]; ok {
		isModelReady = p.State() == process.StateReady
	}
	shouldShowLoading := data.Streaming && data.SendLoadingState && isLoadingPath(req.URL.Path) && !isModelReady

	ls := &loadStream{cancel: func() {}}
	if shouldShowLoading {
		var swapCtx context.Context
		swapCtx, ls.cancel = context.WithCancel(req.Context())
		ls.lw = newLoadingWriter(b.logger, data.ModelID, w, req)
		go ls.lw.start(swapCtx)
		go ls.forwardPositions(swapCtx, hr.PositionCh)
	}
	return ls
}

// forwardPositions relays queue positions into the loading stream until ctx
// ends.
func (ls *loadStream) forwardPositions(ctx context.Context, positions <-chan int) {
	for ctx.Err() == nil {
		select {
		case pos := <-positions:
			ls.lw.setUpdate(fmt.Sprintf("Queue position: #%d", pos))
		case <-ctx.Done():
		}
	}
}

// finish stops the loading stream and fences its goroutine off from the
// ResponseWriter before the real handler (or ServeHTTP's return) reclaims it.
// release() must run even when waitForCompletion times out: otherwise a
// still-streaming goroutine flushes a finalized response and panics on the
// recycled *bufio.Writer.
//
// A non-nil streamErr is framed into the stream first, while writes still
// reach the client: the 200 is already committed, so this is the only way
// the error can be reported at all.
func (ls *loadStream) finish(streamErr error) {
	ls.cancel()
	if ls.lw != nil {
		ls.lw.waitForCompletion(1 * time.Second)
		if streamErr != nil {
			ls.lw.sendError(streamErr)
		}
		ls.lw.release()
	}
}

// reportError sends err as a normal error response, for the paths where no
// loading stream was live to carry it in-band. When one was, finish has
// already framed it into the stream and a second report would append a
// bare JSON line that SSE parsers discard.
func (ls *loadStream) reportError(w http.ResponseWriter, req *http.Request, err error) {
	if ls.lw == nil {
		swaputil.SendError(w, req, err)
	}
}

// awaitResponse waits for the scheduler to grant hr. It reports false when
// ServeHTTP must return: the client left or the router is shutting down.
func (b *baseRouter) awaitResponse(w http.ResponseWriter, req *http.Request, hr scheduler.HandlerReq, ls *loadStream) (scheduler.HandlerResp, bool) {
	var resp scheduler.HandlerResp
	select {
	case resp = <-hr.Respond:
		// Pass the dispatch error in so it is framed into the stream before
		// release fences the writer; a nil error just ends the stream.
		ls.finish(resp.Err)
	case <-req.Context().Done():
		// The client is gone, so there is nobody to report to.
		ls.finish(nil)
		// Notify the scheduler so it can prune this request from its queue
		// and swap waiters. Without this, a queued request whose client left
		// would sit in the scheduler until drainQueue eventually starts a
		// wasted model load for it.
		select {
		case b.cancelCh <- hr:
		case <-b.shutdownCtx.Done():
		}
		return resp, false
	case <-b.shutdownCtx.Done():
		shutdownErr := fmt.Errorf("%s is shutting down", b.name)
		ls.finish(shutdownErr)
		ls.reportError(w, req, shutdownErr)
		return resp, false
	}
	return resp, true
}
