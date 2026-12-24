package testutil

import (
	"io"
	"sync/atomic"

	"github.com/chenxyzl/grain/internal/remote"
)

// FailingSendStream implements remote.Remoting_ListenClient whose Send always returns Err.
type FailingSendStream struct {
	remote.Remoting_ListenClient
	Err   error
	Sends atomic.Int32
}

func (s *FailingSendStream) Send(*remote.Envelope) error {
	s.Sends.Add(1)
	return s.Err
}

func (s *FailingSendStream) CloseSend() error { return nil }

// DelayedStreamEnd blocks Recv until Release is closed, then returns io.EOF.
type DelayedStreamEnd struct {
	remote.Remoting_ListenClient
	Entered chan struct{}
	Release chan struct{}
}

func (s *DelayedStreamEnd) Recv() (*remote.Envelope, error) {
	close(s.Entered)
	<-s.Release
	return nil, io.EOF
}
