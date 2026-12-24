package message

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestCustomProto(t *testing.T) {
	test := &BroadcastPublishProtoWrapper{&Initialize{}}
	if got := proto.MessageName(test); got != proto.MessageName(&Initialize{}) {
		t.Fatalf("got %q, want %q", got, proto.MessageName(&Initialize{}))
	}
}

// errors.Is must match on the code and ignore Des.
func TestErrCodeIs(t *testing.T) {
	err := WithErrCode(CodeActorNotFound, "actor not found")
	if !errors.Is(err, CodeActorNotFound) {
		t.Fatal("want match on the same code")
	}
	if errors.Is(err, CodeAskNotRunning) {
		t.Fatal("want no match on a different code")
	}
	if !errors.Is(err, WithErrCode(CodeActorNotFound, "totally different words")) {
		t.Fatal("want match against another ErrCode with the same code")
	}
	if !errors.Is(fmt.Errorf("ask target %q: %w", "player/1", err), CodeActorNotFound) {
		t.Fatal("want match through a wrap")
	}
	if errors.Is(err, errors.New("boom")) {
		t.Fatal("want no match against a plain error")
	}
	var nilErr *ErrCode
	if nilErr.Is(CodeActorNotFound) {
		t.Fatal("want no match on a nil ErrCode")
	}
}
