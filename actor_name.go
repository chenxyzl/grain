package grain

import (
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidName is returned by SpawnNamed and ClusterRef for invalid names.
var ErrInvalidName = errors.New("grain: invalid actor name")

// An actor id is "type/kind/name" plus an optional "@addr", split on exactly those separators, so a
// name carrying one of them parses into a DIFFERENT id than it was built from — and, when the piece
// count no longer matches, into an id with every field empty. Such a ref is unroutable in a way
// nothing reports: isCluster() is false, so the address lookup returns "", the send is dropped, and
// no node can ever activate it. Grain names routinely come from user data, hence the check.
const invalidNameChars = "/@"

// validateActorName reports whether name may be used as an actor or grain name. Names must be
// non-empty and free of '/' and '@', which are the actor-id separators.
func validateActorName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: name is empty", ErrInvalidName)
	}
	if i := strings.IndexAny(name, invalidNameChars); i >= 0 {
		return fmt.Errorf("%w: %q contains %q, which separates the parts of an actor id",
			ErrInvalidName, name, name[i])
	}
	return nil
}

// validateKindName is shared by all public entry points that accept a kind.
func validateKindName(kind string) error {
	switch kind {
	case defaultLocalKind, defaultSystemKind, defaultReplyKind, defaultWriteStreamKind:
		return fmt.Errorf("%w: kind %q is reserved", ErrInvalidName, kind)
	}
	if kind == "" {
		return fmt.Errorf("%w: kind is empty", ErrInvalidName)
	}
	if i := strings.IndexAny(kind, invalidNameChars); i >= 0 {
		return fmt.Errorf("%w: kind %q contains %q, which separates the parts of an actor id",
			ErrInvalidName, kind, kind[i])
	}
	return nil
}
