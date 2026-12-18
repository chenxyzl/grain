package message

import (
	"errors"
	"strconv"
)

type Code int32

const (
	CodeErr           Code = -1 //all err
	CodeActorNotFound Code = -2 //actor not found
	//CodeAskNotRunning: a blocking Ask was attempted outside the actor's running phase (from
	//Started() or PreStop()). Distinguishes that programming error from runtime failures.
	CodeAskNotRunning Code = -3
	// CodeAskInvalidContext: Ask was called outside the owning actor handler goroutine.
	CodeAskInvalidContext Code = -4
	// CodeSystemStopping: the system no longer accepts new Ask requests.
	CodeSystemStopping Code = -5
	CodeAskTimeout     Code = -6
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
	}
	return "ErrCode, code:" + strconv.Itoa(int(c))
}

func (x *ErrCode) Error() string {
	return "ErrCode, code:" + strconv.Itoa(int(x.Code)) + ", des:" + x.Des
}

// Is matches by CODE only, ignoring Des; that is what makes errors.Is work on an ErrCode
// instead of comparing raw int32s. target may be a Code (usual) or another *ErrCode, where only
// codes are compared, so a different description still matches. Anything else does not match.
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

// CodeOf pulls the Code out of an error chain, reporting false if there is none. Use it to
// switch over several codes at once, where a chain of errors.Is calls would be clumsy.
func CodeOf(err error) (Code, bool) {
	var e *ErrCode
	if errors.As(err, &e) && e != nil {
		return Code(e.Code), true
	}
	var c Code
	if errors.As(err, &c) {
		return c, true
	}
	return 0, false
}

func WithErr(des string) *ErrCode {
	return &ErrCode{Code: int32(CodeErr), Des: des}
}

func WithErrCode(code Code, des ...string) *ErrCode {
	var allDes string
	for _, de := range des {
		if allDes == "" {
			allDes = de
		} else {
			allDes = allDes + "\n" + de
		}
	}
	return &ErrCode{Code: int32(code), Des: allDes}
}
