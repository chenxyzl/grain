package grain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/chenxyzl/grain/internal/remote"
	"github.com/chenxyzl/grain/internal/uuid"
)

var (
	ErrNotStarted     = errors.New("grain: system has not started")
	ErrAlreadyStarted = errors.New("grain: system already started")
	ErrDrainTimeout   = errors.New("grain: actors did not stop before the drain deadline")
)

type systemPhase uint32

const (
	systemCreated systemPhase = iota
	systemStarting
	systemRunning
	systemStopping // startup aborted or no services published
	systemDraining // running services remain available for teardown
	systemStopped
)

func (p systemPhase) isStopping() bool {
	switch p {
	case systemStopping, systemDraining, systemStopped:
		return true
	default:
		return false
	}
}

// Services are published in Running and remain available for cleanup during Draining.
func (p systemPhase) servicesAvailable() bool { return p == systemRunning || p == systemDraining }

// systemLifecycle owns system phase transitions and their paired milestone channels:
// stopping closes once on first entry into isStopping(), and done closes once on entry
// into systemStopped. Readers observe phase lock-free via current().
type systemLifecycle struct {
	mu          sync.Mutex
	phase       atomic.Uint32
	cancelStart context.CancelCauseFunc
	stopping    chan struct{} // closed once when phase transitions into isStopping()
	done        chan struct{} // closed once when phase transitions into systemStopped
	stopErr     error         // written before entering systemStopped; read only after done closes
}

func newSystemLifecycle() systemLifecycle {
	return systemLifecycle{
		stopping: make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (l *systemLifecycle) current() systemPhase { return systemPhase(l.phase.Load()) }

// setPhaseLocked advances phase and closes any milestone channels newly reached.
// Shutdown milestones are monotonic, so each channel closes at most once.
func (l *systemLifecycle) setPhaseLocked(next systemPhase) {
	prev := l.current()
	if prev == next {
		return
	}
	if prev == systemStopped || (prev.isStopping() && !next.isStopping()) {
		panic(fmt.Sprintf("grain: invalid lifecycle phase transition %d -> %d", prev, next))
	}
	l.phase.Store(uint32(next))
	if !prev.isStopping() && next.isStopping() && l.stopping != nil {
		close(l.stopping)
	}
	if next == systemStopped && l.done != nil {
		close(l.done)
	}
}

func (x *System) isStopping() bool              { return x.lifecycle.current().isStopping() }
func (x *System) running() bool                 { return x.lifecycle.current() == systemRunning }
func (x *System) stoppingChan() <-chan struct{} { return x.lifecycle.stopping }

func (x *System) admissionError() error {
	phase := x.lifecycle.current()
	if phase.isStopping() {
		return ErrSystemStopping
	}
	if phase != systemRunning {
		return ErrNotStarted
	}
	return nil
}

// Start owns partial resources until commitStart publishes them or requests rollback.
func (l *systemLifecycle) beginStart(ctx context.Context) (context.Context, error) {
	if ctx == nil {
		return nil, errors.New("grain: nil context")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	phase := l.current()
	if phase.isStopping() {
		return nil, ErrSystemStopping
	}
	if phase != systemCreated {
		return nil, ErrAlreadyStarted
	}
	startup, cancel := context.WithCancelCause(ctx)
	l.cancelStart = cancel
	l.setPhaseLocked(systemStarting)
	return startup, nil
}

func (l *systemLifecycle) commitStart(startup context.Context, err error, initialized chan struct{}) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	cancel := l.cancelStart
	l.cancelStart = nil
	if cause := context.Cause(startup); cause != nil {
		if err == nil || errors.Is(cause, ErrSystemStopping) {
			err = fmt.Errorf("start system: %w", cause)
		}
	}
	if err != nil {
		l.setPhaseLocked(systemStopping)
	} else {
		l.setPhaseLocked(systemRunning)
	}
	close(initialized)
	cancel(nil)
	return err
}

// beginShutdown transitions into Draining or Stopping at most once.
// It reports whether the caller should run cleanup and whether the cluster provider started.
func (l *systemLifecycle) beginShutdown(cause error) (runCleanup bool, providerStarted bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	phase := l.current()
	if phase.isStopping() {
		return false, false
	}
	if phase == systemRunning {
		l.setPhaseLocked(systemDraining)
	} else {
		l.setPhaseLocked(systemStopping)
	}
	if phase == systemStarting {
		// Start still owns partially constructed resources and will unwind them.
		if cause == nil {
			cause = ErrSystemStopping
		}
		l.cancelStart(cause)
		return false, false
	}
	return true, phase == systemRunning
}

// finishStop records the terminal error and publishes systemStopped (closing done).
// Only the first call takes effect so stopErr is immutable once done closes.
func (l *systemLifecycle) finishStop(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current() == systemStopped {
		return
	}
	l.stopErr = err
	l.setPhaseLocked(systemStopped)
}

func (l *systemLifecycle) waitDone(ctx context.Context) error {
	select {
	case <-l.done:
		return l.stopErr
	default:
	}
	select {
	case <-l.done:
		return l.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start initializes a single-use system. ctx bounds startup only.
func (x *System) Start(ctx context.Context) error {
	startup, err := x.lifecycle.beginStart(ctx)
	if err != nil {
		return err
	}
	initialized := make(chan struct{})
	providerStarted, err := x.startServices(startup, initialized)
	err = x.lifecycle.commitStart(startup, err, initialized)
	if err != nil {
		cause := err
		if errors.Is(err, ErrSystemStopping) {
			cause = nil
		}
		x.cleanup(cause, providerStarted)
	}
	return err
}

// The provider rolls back its own partial start. After success cleanup owns it.
func (x *System) startServices(startup context.Context, initialized <-chan struct{}) (bool, error) {
	if err := startup.Err(); err != nil {
		return false, err
	}
	x.rpcService = remote.NewRpcServer(func(e *remote.Envelope) {
		<-initialized
		if x.lifecycle.current().servicesAvailable() {
			x.recvEnvelope(e)
		}
	}, x.config.grpcListenAddr, x.fail, x.Logger(), x.config.serverOptions...)
	if x.config.grpcAdvertiseAddr != "" {
		x.rpcService.SetAdvertiseAddr(x.config.grpcAdvertiseAddr)
	}
	if err := x.rpcService.Start(); err != nil {
		return false, fmt.Errorf("start RPC server: %w", err)
	}
	x.addr = x.rpcService.Addr()
	x.logger.Store(x.Logger().With("system", x.addr))
	if err := x.clusterProvider.start(startup, x.fail, x.clusterMemberChanged, x.addr, x.config, x.Logger()); err != nil {
		if cause := context.Cause(startup); cause != nil {
			return false, fmt.Errorf("start cluster provider: %w", cause)
		}
		return false, fmt.Errorf("start cluster provider: %w", err)
	}
	return true, x.initRuntime(startup, x.config.state.NodeId)
}

func (x *System) initRuntime(ctx context.Context, nodeID uint64) error {
	ids, err := uuid.NewUUID(nodeID)
	if err != nil {
		return err
	}
	x.ids = ids
	x.askId = ids.AskStartID()
	x.logger.Store(x.Logger().With("node", nodeID))
	stream := newEventStream(nodeID, x.clusterProvider, x.config.getEventStreamWatchPath())
	stream.startup = ctx
	stream.initialized = make(chan error, 1)
	ref, err := x.spawnNamed(func() Actor {
		return stream
	}, eventStreamWatchName, withBuiltinKind(defaultSystemKind), WithStopFirst(false))
	if err != nil {
		return fmt.Errorf("start event stream: %w", err)
	}
	if err := <-stream.initialized; err != nil {
		return fmt.Errorf("start event stream: %w", err)
	}
	x.eventStream = ref
	return nil
}

// Done closes after cleanup, including failed startup and fatal provider errors.
// If Shutdown reports ErrDrainTimeout, active handlers can outlive Done.
func (x *System) Done() <-chan struct{} { return x.lifecycle.done }

// Shutdown initiates cleanup once. Cancellation stops this caller's wait.
// Cleanup continues with the configured drain deadlines and lease safeguards.
func (x *System) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return errors.New("grain: nil context")
	}
	x.beginShutdown(nil)
	return x.lifecycle.waitDone(ctx)
}

func (x *System) fail(err error) {
	x.Logger().Error("system stopping", "err", err)
	x.beginShutdown(err)
}

func (x *System) beginShutdown(cause error) {
	if runCleanup, providerStarted := x.lifecycle.beginShutdown(cause); runCleanup {
		go x.cleanup(cause, providerStarted)
	}
}

func (x *System) cleanup(cause error, providerStarted bool) {
	businessDrained, allDrained := x.drainAllActors()
	if !allDrained {
		cause = errors.Join(cause, ErrDrainTimeout)
	}
	if providerStarted && x.clusterProvider != nil {
		x.clusterProvider.stop(businessDrained)
	}
	if x.rpcService != nil {
		cause = errors.Join(cause, x.rpcService.Stop())
	}
	x.lifecycle.finishStop(cause)
}
