package grain

// WithMailboxSize sets the mailbox's INITIAL capacity (default 8). The mailbox doubles on
// demand up to its max size, so this is only a floor: raise it to pre-reserve for a kind known to
// burst and skip the doublings. It trades memory per actor against a one-off growth cost and does
// not affect steady-state throughput. See WithMailboxMaxSize for the ceiling.
func WithMailboxSize(size int) ActorOption {
	return func(opts *actorOptions) {
		opts.mailboxInitSize = size
	}
}

// WithMailboxMaxSize sets the mailbox's MAX capacity (default 4096). Once full at this size,
// further messages overflow to a dead letter instead of blocking the sender.
func WithMailboxMaxSize(size int) ActorOption {
	return func(opts *actorOptions) {
		opts.mailboxMaxSize = size
	}
}

// WithStopFirst(false) drains this actor after ordinary actors and before internal services.
func WithStopFirst(poisonFirstOnQuit bool) ActorOption {
	return func(opts *actorOptions) {
		opts.poisonFirstOnQuit = poisonFirstOnQuit
	}
}

// WithKindName assigns a custom local kind. Framework kinds are reserved.
func WithKindName(kindName string) ActorOption {
	return func(opts *actorOptions) {
		if err := validateKindName(kindName); err != nil {
			opts.kindErr = err
			return
		}
		opts.kind = kindName
	}
}
func withBuiltinKind(kindName string) ActorOption {
	return func(opts *actorOptions) {
		opts.kind = kindName
	}
}
