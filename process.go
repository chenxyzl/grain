package grain

type process interface {
	self() ActorRef
	opts() *actorOptions
	init()
	send(ctx Context)
	//poison requests a stop. Non-blocking: never enqueues, so it is safe to call while holding locks.
	poison()
	interruptDrain()
}
