package grain

import (
	"testing"
)

func TestActorRefFieldsAndValidity(t *testing.T) {
	id1 := newDirectActorRef("player", "123", "[::]:39318", nil)
	id2 := newClusterActorRef("home", "456", nil)
	if id1.ID() != defaultActDirect+"/player/123@[::]:39318" {
		t.Errorf("got %q", id1.ID())
	}
	if id1.Kind() != "player" || id1.Name() != "123" || id1.directAddress() != "[::]:39318" || !id1.isDirect() || !id1.isValid() {
		t.Errorf("unexpected direct ref fields: %+v", id1)
	}
	if id2.Kind() != "home" || id2.Name() != "456" || id2.directAddress() != "" || !id2.isCluster() || !id2.isValid() {
		t.Errorf("unexpected cluster ref fields: %+v", id2)
	}
	bad := newActorRefFromAID("direct/player/123@a@b", nil)
	if bad.isValid() {
		t.Errorf("malformed double-@ AID should be invalid")
	}
	var nilRef *ActorRef
	if nilRef.ID() != "" || nilRef.Kind() != "" || nilRef.Name() != "" || nilRef.isValid() {
		t.Errorf("nil ActorRef accessors should be nil-safe")
	}
	nilRef.Tell(nil)
	nilRef.Poison()
}
