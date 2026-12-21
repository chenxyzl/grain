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

// mu protects startup and shutdown transitions. The cleanup owner alone
// publishes stopped. Readers acquire initialized resources via current().
type systemLifecycle struct {
	mu             sync.Mutex
	phase          atomic.Uint32
	cancelStart    context.CancelCauseFunc
	stopping       chan struct{} // closed once upon entering Stopping/Draining/Stopped
	stoppingClosed bool
	done           chan struct{}
	stopErr        error // read only after done closes
}

type systemPhase uint32

const (
	systemCreated systemPhase = iota
	systemStarting
	systemRunning
	systemStopping // startup aborted or no services published
	systemDraining // running services remain available for teardown
	systemStopped
)

func (l *systemLifecycle) current() systemPhase   { return systemPhase(l.phase.Load()) }
func (l *systemLifecycle) setPhase(p systemPhase) { l.phase.Store(uint32(p)) }

func (l *systemLifecycle) closeStoppingLocked() {
	if l.stopping != nil && !l.stoppingClosed {
		l.stoppingClosed = true
		close(l.stopping)
	}
}

func (l *systemLifecycle) markStopping() {
	l.mu.Lock()
	l.closeStoppingLocked()
	l.mu.Unlock()
}

var closedChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

func (x *System) stoppingChan() <-chan struct{} {
	if x.lifecycle.stopping != nil {
		return x.lifecycle.stopping
	}
	if x.isStopping() {
		return closedChan
	}
	return nil
}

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

func (x *System) isStopping() bool { return x.lifecycle.current().isStopping() }
func (x *System) running() bool    { return x.lifecycle.current() == systemRunning }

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
	l.setPhase(systemStarting)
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
		l.setPhase(systemStopping)
		l.closeStoppingLocked()
	} else {
		l.setPhase(systemRunning)
	}
	close(initialized)
	cancel(nil)
	return err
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
	select {
	case <-x.lifecycle.done:
		return x.lifecycle.stopErr
	default:
	}
	select {
	case <-x.lifecycle.done:
		return x.lifecycle.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (x *System) fail(err error) {
	x.Logger().Error("system stopping", "err", err)
	x.beginShutdown(err)
}

func (x *System) beginShutdown(cause error) {
	x.lifecycle.mu.Lock()
	defer x.lifecycle.mu.Unlock()
	phase := x.lifecycle.current()
	if phase.isStopping() {
		return
	}
	if phase == systemRunning {
		x.lifecycle.setPhase(systemDraining)
	} else {
		x.lifecycle.setPhase(systemStopping)
	}
	x.lifecycle.closeStoppingLocked()
	if phase == systemStarting {
		// Start still owns partially constructed resources and will unwind them.
		if cause == nil {
			cause = ErrSystemStopping
		}
		x.lifecycle.cancelStart(cause)
		return
	}
	go x.cleanup(cause, phase == systemRunning)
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
	x.lifecycle.stopErr = cause
	x.lifecycle.setPhase(systemStopped)
	close(x.lifecycle.done)
}
