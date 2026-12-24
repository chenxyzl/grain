package message

import (
	"strconv"
)

type Code int32

const (
	CodeErr               Code = -1  // generic error
	CodeActorNotFound     Code = -2  // actor not found
	CodeAskNotRunning     Code = -3  // Ask attempted outside the actor's running phase
	CodeAskInvalidContext Code = -4  // Ask called outside the owning actor handler goroutine
	CodeSystemStopping    Code = -5  // system is stopping
	CodeAskTimeout        Code = -6  // Ask reply timed out
	CodeMailboxOverflow   Code = -7  // target mailbox overflowed
	CodeRemoteUnreachable Code = -8  // remote peer stream unreachable
	CodeActorStopped      Code = -9  // target actor already stopped
	CodeForwardHopLimit   Code = -10 // message exceeded remote forwarding hop limit
	CodeNilTarget         Code = -11 // target actor reference is nil
)

// Error provides a stable description for a framework code.
func (c Code) Error() string {
	switch c {
	case CodeActorNotFound:
		return "actor not found"
	case CodeAskNotRunning:
		return "ask requires a running actor"
	case CodeAskInvalidContext:
		return "ask requires the owning actor handler goroutine"
	case CodeSystemStopping:
		return "actor system is stopping"
	case CodeAskTimeout:
		return "ask reply timeout"
	case CodeMailboxOverflow:
		return "mailbox overflow"
	case CodeRemoteUnreachable:
		return "remote node unreachable"
	case CodeActorStopped:
		return "actor stopped"
	case CodeForwardHopLimit:
		return "forward hop limit exceeded"
	case CodeNilTarget:
		return "target actor is nil"
	}
	return "ErrCode, code:" + strconv.Itoa(int(c))
}

func (x *ErrCode) Error() string {
	return "ErrCode, code:" + strconv.Itoa(int(x.Code)) + ", des:" + x.Des
}

// Is matches by CODE only, ignoring Des; that is what makes errors.Is work on an ErrCode
// instead of comparing raw int32s.
func (x *ErrCode) Is(target error) bool {
	if x == nil {
		return false
	}
	switch t := target.(type) {
	case Code:
		return x.Code == int32(t)
	case *ErrCode:
		return t != nil && x.Code == t.Code
	}
	return false
}

func WithErr(des string) *ErrCode {
	return &ErrCode{Code: int32(CodeErr), Des: des}
}

func WithErrCode(code Code, des string) *ErrCode {
	return &ErrCode{Code: int32(code), Des: des}
}
