package grain

func withOptsDirectSelf(name string, address string, system *System) ActorOption {
	return func(opts *actorOptions) {
		opts.selfRef = newDirectActorRef(opts.kind, name, address, system)
	}
}
func withOptsClusterSelf(actorRef ActorRef) ActorOption {
	return func(opts *actorOptions) {
		opts.selfRef = actorRef
		opts.kind = opts.selfRef.Kind()
	}
}
