package grain

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

// The shared singletons get marshalled concurrently on the remote send path (one write_stream
// actor per peer), and proto.Marshal writes the generated struct's sizeCache. Run under -race.
func TestConcurrentMarshalOfSharedSingletons(t *testing.T) {
	for name, msg := range map[string]proto.Message{
		"msgPoison":     msgPoison,
		"msgInitialize": msgInitialize,
	} {
		t.Run(name, func(t *testing.T) {
			var wg sync.WaitGroup
			for range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 2000 {
						if _, err := proto.Marshal(msg); err != nil {
							t.Error(err)
							return
						}
					}
				}()
			}
			wg.Wait()
		})
	}
}

func TestAskErrorDoesNotExposeWireMessage(t *testing.T) {
	ch := make(chan proto.Message, 1)
	m := message.WithErrCode(message.CodeActorNotFound, "original")
	ch <- m
	_, err := awaitReply[proto.Message](t.Context(), ch, time.Second)
	m.Des = "changed"
	if !errors.Is(err, ErrActorNotFound) || !strings.Contains(err.Error(), "original") {
		t.Fatal(err)
	}
}

func TestFrameworkErrorRoundTrip(t *testing.T) {
	for _, entry := range replyCodes {
		err := fmt.Errorf("wrapped: %w", entry.cause)
		got := decodeReplyError(encodeReplyError(err))
		if !errors.Is(got, entry.cause) || got.Error() != err.Error() {
			t.Fatalf("round trip: %v", got)
		}
	}
}
