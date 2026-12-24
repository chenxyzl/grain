package grain

import (
	"errors"

	"github.com/chenxyzl/grain/internal/message"
)

var (
	ErrActorNotFound     = errors.New("grain: actor not found")
	ErrActorStopped      = errors.New("grain: actor stopped")
	ErrAskInvalidContext = errors.New("grain: ask requires the owning actor handler goroutine")
	ErrAskNotRunning     = errors.New("grain: ask requires a running actor")
	ErrAskTimeout        = errors.New("grain: ask reply timeout")
	ErrForwardHopLimit   = errors.New("grain: forward hop limit exceeded")
	ErrMailboxOverflow   = errors.New("grain: mailbox overflow")
	ErrNilMessage        = errors.New("grain: message is nil")
	ErrNilTarget         = errors.New("grain: target actor is nil")
	ErrRemoteUnreachable = errors.New("grain: remote node unreachable")
	ErrSystemStopping    = errors.New("grain: system is stopping")
)

// The wire protocol preserves known framework error identities alongside description text.
var replyCodes = [...]struct {
	cause error
	code  message.Code
}{
	{ErrActorNotFound, message.CodeActorNotFound},
	{ErrActorStopped, message.CodeActorStopped},
	{ErrAskInvalidContext, message.CodeAskInvalidContext},
	{ErrAskNotRunning, message.CodeAskNotRunning},
	{ErrAskTimeout, message.CodeAskTimeout},
	{ErrForwardHopLimit, message.CodeForwardHopLimit},
	{ErrMailboxOverflow, message.CodeMailboxOverflow},
	{ErrNilTarget, message.CodeNilTarget},
	{ErrRemoteUnreachable, message.CodeRemoteUnreachable},
	{ErrSystemStopping, message.CodeSystemStopping},
}

func encodeReplyError(err error) *message.ErrCode {
	for _, entry := range replyCodes {
		if errors.Is(err, entry.cause) {
			return message.WithErrCode(entry.code, err.Error())
		}
	}
	return message.WithErr(err.Error())
}

func decodeReplyError(msg *message.ErrCode) error {
	for _, entry := range replyCodes {
		if int32(entry.code) == msg.Code {
			if msg.Des == "" || msg.Des == entry.cause.Error() {
				return entry.cause
			}
			return replyError{msg.Des, entry.cause}
		}
	}
	return errors.New(msg.Error())
}

// replyError preserves the transmitted description and supports errors.Is without
// exposing a mutable protobuf object or appending a code on every forward.
type replyError struct {
	description string
	cause       error
}

func (e replyError) Error() string { return e.description }
func (e replyError) Unwrap() error { return e.cause }

var (
	msgInitialize = &message.Initialize{}
	msgPoison     = &message.Poison{}
)
