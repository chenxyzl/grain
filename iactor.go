package grain

// Producer builds a new actor instance; the framework calls it once per activation.
type Producer func() Actor
type kindConfig struct {
	producer Producer
	opts     []ActorOption
}

// Actor actor interface
type Actor interface {
	//inner api, for inherit auth
	_init(self ActorRef)               //for bind self
	_bindExecutionGate(*executionGate) // binds actor-local execution authority before publication

	// Started runs once before Receive. Roll back partial acquisitions here
	// if initialization panics or exits without returning.
	Started()
	// PreStop runs only if Started returned normally, after active handlers finish.
	PreStop()
	//Receive one message; the only place user logic runs
	Receive(ctx Context)
}
