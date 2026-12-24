package grain

import (
	"fmt"
	"sync"

	"github.com/chenxyzl/grain/internal/ghelper"
	"github.com/chenxyzl/grain/internal/ringbuffer"
)

// processorCreator serializes construction of the same ID, across both spawn
// policies. The bookkeeping mutex is never held while calling user producers.
// Slots exist only while creators are using or waiting for them.
type processorCreator struct {
	mu     sync.Mutex
	active map[string]*processorCreationSlot
}

type processorCreationSlot struct {
	mu    sync.Mutex
	users int // protected by processorCreator.mu, includes waiting callers
}

func (c *processorCreator) lock(id string) *processorCreationSlot {
	c.mu.Lock()
	if c.active == nil {
		c.active = make(map[string]*processorCreationSlot)
	}
	slot := c.active[id]
	if slot == nil {
		slot = &processorCreationSlot{}
		c.active[id] = slot
	}
	slot.users++
	c.mu.Unlock()
	slot.mu.Lock()
	return slot
}

func (c *processorCreator) unlock(id string, slot *processorCreationSlot) {
	slot.mu.Unlock()
	c.mu.Lock()
	slot.users--
	if slot.users == 0 {
		delete(c.active, id)
	}
	c.mu.Unlock()
}

// spawnNewProcessor reserves the ID before invoking the producer. A duplicate
// returns ErrNameExists without constructing an unused actor instance.
func spawnNewProcessor(system *System, opts actorOptions) (*processorMailBox, error) {
	return createProcessor(system, opts, false)
}

func getOrSpawnProcessor(system *System, opts actorOptions) (*processorMailBox, error) {
	if proc := system.registry.lookup(opts.selfRef.ID()); proc != nil {
		return proc, nil
	}
	return createProcessor(system, opts, true)
}

// Serialize construction per ID. Failed construction never reaches the registry.
func createProcessor(system *System, opts actorOptions, reuse bool) (*processorMailBox, error) {
	id := opts.selfRef.ID()
	creator := &system.processorCreation
	slot := creator.lock(id)
	defer creator.unlock(id, slot)
	registry := system.registry
	if existing := registry.lookup(id); existing != nil {
		if reuse {
			return existing, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrNameExists, id)
	}
	if system.isStopping() || registry.closed.Load() {
		return nil, ErrSystemStopping
	}
	proc, err := constructProcessor(system, opts)
	if err != nil {
		return nil, err
	}
	actual, inserted := registry.register(id, proc)
	if !inserted {
		if actual == nil {
			return nil, ErrSystemStopping
		}
		if reuse {
			return actual, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrNameExists, id)
	}
	proc.init()
	return proc, nil
}

func constructProcessor(system *System, opts actorOptions) (proc *processorMailBox, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			system.Logger().Error("actor construction failed", "actor", opts.selfRef.ID(), "panic", failure, "stack", ghelper.StackTrace())
			err = fmt.Errorf("grain: activation failed for %s", opts.selfRef.ID())
		}
	}()
	return buildProcessor(system, opts)
}

// Bind the actor and enqueue Initialize before publication, so an external send
// cannot overtake startup even if it schedules the drainer before init is called.
func buildProcessor(system *System, opts actorOptions) (*processorMailBox, error) {
	receiver := opts.producer()
	if receiver == nil {
		return nil, fmt.Errorf("grain: producer returned nil actor for %s", opts.selfRef.ID())
	}
	proc := &processorMailBox{
		actorOptions: opts,
		system:       system,
		mailbox:      ringbuffer.New[mailboxEntry](int64(opts.mailboxInitSize), int64(opts.mailboxMaxSize)),
		receiver:     receiver,
	}
	proc.initializeScheduling()
	return proc, nil
}
