package grain

// Producer builds a new actor instance; the framework calls it once per activation.
type Producer func() Actor

type kindConfig struct {
	producer Producer
	opts     []ActorOption
}

// Actor defines an actor's lifecycle and message handler. Implementations embed BaseActor,
// which satisfies the unexported _bind hook and provides default no-op Started and PreStop.
type Actor interface {
	_bind(self *ActorRef, gate *executionGate)

	// Started runs once before Receive. Return a non-nil error (or panic) to abort
	// activation; PreStop is skipped when Started fails, so roll back any partial
	// acquisitions before returning.
	Started() error

	// PreStop runs only if Started returned nil, after queued messages and active
	// handlers finish.
	PreStop()

	// Receive handles one message; the only place serialized user logic runs.
	// ctx is passed by value and may be copied or retained across goroutines for deferred
	// Reply/ReplyError/Forward. Message() still shares the underlying proto.Message (proto.Clone
	// before concurrent mutation), and async goroutines must not touch actor state or call BaseActor.Ask.
	Receive(ctx Context)
}
