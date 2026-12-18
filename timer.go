package grain

import (
	"context"
	"errors"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
)

// timerGroup binds callbacks to one system or activation. The lock covers
// publication, cancellation and rearming, never the callback itself.
type timerGroup struct {
	mu     sync.Mutex
	timers map[*time.Timer]struct{}
	closed bool
}

func (g *timerGroup) schedule(delay, interval time.Duration, fn func()) (context.CancelFunc, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, errTimerClosed
	}
	if g.timers == nil {
		g.timers = make(map[*time.Timer]struct{})
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		g.mu.Lock()
		_, active := g.timers[timer]
		if interval == 0 {
			delete(g.timers, timer)
		}
		g.mu.Unlock()
		if !active {
			return
		}
		fn()
		if interval > 0 {
			g.mu.Lock()
			if _, active := g.timers[timer]; active {
				timer.Reset(interval)
			}
			g.mu.Unlock()
		}
	})
	g.timers[timer] = struct{}{}
	return func() {
		g.mu.Lock()
		delete(g.timers, timer)
		timer.Stop()
		g.mu.Unlock()
	}, nil
}

func (g *timerGroup) stop() {
	g.mu.Lock()
	g.closed = true
	for timer := range g.timers {
		timer.Stop()
	}
	g.timers = nil
	g.mu.Unlock()
}

func startTimer(initial, interval time.Duration, fn func()) context.CancelFunc {
	if interval <= 0 {
		panic(ErrInvalidInterval)
	}
	cancel, _ := new(timerGroup).schedule(initial, interval, fn)
	return cancel
}

var errTimerClosed = errors.New("grain: timer owner stopped")
var ErrInvalidInterval = errors.New("grain: schedule interval must be positive")

// ScheduleOnce targets an address until delivery, cancellation or system shutdown.
// Registration requires a running system.
// The message is shared with the recipient. Do not mutate it after scheduling.
func (s *System) ScheduleOnce(target ActorRef, delay time.Duration, msg proto.Message) (context.CancelFunc, error) {
	return s.scheduleMessage(target, delay, 0, msg)
}

// ScheduleRepeated sends the same message on each tick. Keep it immutable.
// Use BaseActor.ScheduleRepeated to bind the timer to one activation.
func (s *System) ScheduleRepeated(target ActorRef, initial, interval time.Duration, msg proto.Message) (context.CancelFunc, error) {
	if interval <= 0 {
		return nil, ErrInvalidInterval
	}
	return s.scheduleMessage(target, initial, interval, msg)
}
func (s *System) scheduleMessage(target ActorRef, initial, interval time.Duration, msg proto.Message) (context.CancelFunc, error) {
	if err := s.admissionError(); err != nil {
		return nil, err
	}
	cancel, err := s.timers.schedule(initial, interval, func() { s.tell(target, msg) })
	if err != nil {
		return nil, ErrSystemStopping
	}
	return cancel, nil
}
