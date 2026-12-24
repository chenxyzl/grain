package grain

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	remote2 "github.com/chenxyzl/grain/internal/remote"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	defaultStreamDialCap = 5 * time.Second
)

// streamWriteActor sends messages to one remote rpcServer over a single gRPC stream.
var _ Actor = (*streamWriteActor)(nil)

type streamWriteActor struct {
	workerDone chan struct{}
	BaseActor
	address     string
	dialOptions []grpc.DialOption
	callOptions []grpc.CallOption

	ctx    context.Context
	cancel context.CancelFunc
	conn   *grpc.ClientConn
	remote remote2.Remoting_ListenClient
}

func newStreamWriterActor(address string, dialOptions []grpc.DialOption, callOptions []grpc.CallOption) *streamWriteActor {
	ctx, cancel := context.WithCancel(context.Background())
	return &streamWriteActor{
		ctx:         ctx,
		cancel:      cancel,
		address:     address,
		dialOptions: dialOptions,
		callOptions: callOptions,
	}
}

func (x *streamWriteActor) Started() error {
	conn, err := grpc.NewClient(x.address, x.dialOptions...)
	if err != nil {
		// Self-poison (returning nil) so already-queued messages drain through Receive and
		// report DeadLetterReasonUnreachable / ErrRemoteUnreachable immediately.
		x.Logger().Error("connect to grpc server err, stop self", "addr", x.address, "err", err)
		x.executionGate.owner.poison()
		return nil
	}
	// Bound the initial stream handshake so a blackholed TCP peer cannot stall Started()
	// for minutes; CAS arbitrates timer vs Listen completion so a late timer cannot cancel
	// an already-established healthy stream.
	var connected atomic.Bool
	dialTimeout := min(x.System().config.shutdownTimeout, defaultStreamDialCap)
	connectTimer := time.AfterFunc(dialTimeout, func() {
		if connected.CompareAndSwap(false, true) {
			x.interrupt()
		}
	})
	stream, err := remote2.NewRemotingClient(conn).Listen(x.ctx, x.callOptions...)
	timedOut := !connected.CompareAndSwap(false, true)
	connectTimer.Stop()
	if err != nil || timedOut || x.ctx.Err() != nil {
		x.interrupt()
		_ = conn.Close()
		if err == nil {
			err = x.ctx.Err()
			if err == nil {
				err = context.DeadlineExceeded
			}
		}
		x.Logger().Error("listen to grpc server err, stop self", "addr", x.address, "err", err)
		x.executionGate.owner.poison()
		return nil
	}
	x.conn = conn
	x.remote = stream
	owner := x.executionGate.owner
	x.workerDone = make(chan struct{})
	go func() {
		defer close(x.workerDone)
		x.watchStream(stream, owner)
	}()
	return nil
}

func (x *streamWriteActor) watchStream(stream remote2.Remoting_ListenClient, owner *processorMailBox) {
	unknownMsg, err := stream.Recv()
	x.interrupt()
	switch {
	case err == nil:
		x.Logger().Warn("streamWriteActor got a msg from remote, but this stream is write-only",
			"address", x.address, "unexpectedMsg", unknownMsg)
	case errors.Is(err, io.EOF):
		x.Logger().Info("streamWriteActor stream closed by peer", "address", x.address)
	case status.Code(err) == codes.Canceled || status.Code(err) == codes.Unavailable:
		x.Logger().Info("streamWriteActor stream closed", "address", x.address,
			"code", status.Code(err))
	default:
		x.Logger().Warn("streamWriteActor stream failed", "address", x.address,
			"code", status.Code(err), "err", err)
	}
	owner.poison()
}

// Called concurrently with Send. ctx and cancel are fixed before publication.
func (x *streamWriteActor) drainUntil(timeout time.Duration) {
	if x.ctx.Err() != nil {
		return
	}
	timer := time.AfterFunc(timeout, x.interrupt)
	context.AfterFunc(x.ctx, func() { timer.Stop() })
}

func (x *streamWriteActor) interrupt() {
	x.cancel()
}

func (x *streamWriteActor) PreStop() {
	defer func() {
		if x.workerDone != nil {
			<-x.workerDone
		}
	}()
	defer x.interrupt()
	if x.remote != nil {
		err := x.remote.CloseSend()
		if err != nil {
			x.Logger().Error("streamWriteActor close grpc send stream err", "address", x.address, "error", err)
		} else {
			eofCap := min(x.System().config.shutdownTimeout, 2*time.Second)
			timer := time.NewTimer(eofCap)
			select {
			case <-x.ctx.Done():
			case <-timer.C:
				x.Logger().Warn("streamWriteActor timed out waiting for peer EOF", "address", x.address)
				x.interrupt()
			}
			timer.Stop()
		}
		x.remote = nil
	}
	if x.conn != nil {
		if err := x.conn.Close(); err != nil {
			x.Logger().Error("streamWriteActor close grpc conn err", "address", x.address, "error", err)
		}
		x.conn = nil
	}
	x.Logger().Info("streamWriteActor Stopped ...", "address", x.address)
}

func (x *streamWriteActor) Receive(ctx Context) {
	msg := ctx.message
	if x.remote == nil {
		x.deadLetter(ctx, DeadLetterReasonUnreachable)
		return
	}
	msgName := string(proto.MessageName(msg))
	content, err := proto.Marshal(msg)
	if err != nil {
		x.Logger().Error("proto marshal err", "from", ctx.Sender(), "target", ctx.target, "msgName", msgName, "msg", msg, "err", err)
		x.deadLetter(ctx, "proto marshal failed: "+err.Error())
		return
	}
	var sender string
	if ctx.sender != nil {
		sender = ctx.sender.ID()
	} else if ctx.replySys != nil {
		sender = formatReplyID(ctx.msgSnId, ctx.replySys.addr)
	}
	// Allocate a fresh Envelope and payload per Send to strictly honor grpc.ClientStream.SendMsg's
	// immutability contract (global tracing, stats handlers, interceptors, and retries may read lazily).
	x.sendToRemote(ctx, &remote2.Envelope{
		Sender:  sender,
		Target:  ctx.target.ID(),
		MsgSnId: ctx.msgSnId,
		MsgName: msgName,
		Content: content,
		Hops:    ctx.hops + 1,
	})
}

func (x *streamWriteActor) deadLetter(ctx Context, reason string) {
	var errMsg *message.ErrCode
	if reason == DeadLetterReasonUnreachable {
		errMsg = message.WithErrCode(message.CodeRemoteUnreachable, "send to remote failed: "+reason)
	} else {
		errMsg = message.WithErr("send to remote failed: " + reason)
	}
	// Avoid bouncing error replies back over the same failed peer stream (which would
	// re-dial the dead peer or emit a secondary dead letter for the internal ErrCode).
	if ctx.isAsk() && (ctx.replySys != nil || ctx.sender == nil || ctx.sender.directAddress() != x.address) {
		x.System().replyFailure(ctx.mailboxEntry, errMsg)
	}
	x.System().emitDeadLetter(DeadLetter{
		Target:  ctx.target,
		Owner:   x.Self(),
		Sender:  ctx.senderRef(),
		Message: ctx.message,
		MsgSnId: ctx.msgSnId,
		Reason:  reason,
	})
}

func (x *streamWriteActor) sendToRemote(ctx Context, msg *remote2.Envelope) {
	err := x.remote.Send(msg)
	if err != nil {
		x.Logger().Error("send envelope err", "address", x.address, "err", err)
		x.deadLetter(ctx, DeadLetterReasonUnreachable)
		x.remote = nil
		x.interrupt()
		if x.conn != nil {
			_ = x.conn.Close()
			x.conn = nil
		}
		x.executionGate.owner.poison()
	}
}
