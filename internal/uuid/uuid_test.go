package uuid

import (
	"math"
	"testing"
)

func TestGenerate(t *testing.T) {
	ids, err := NewUUID(200)
	if err != nil {
		t.Fatal(err)
	}
	v := ids.Generate()
	if v > math.MaxInt64 {
		t.Fatalf("generated id %d exceeds math.MaxInt64 (sign bit set)", v)
	}
	v1 := ParseSortVal(v)
	v2 := ParseNode(v)
	v3 := ParseStep(v)
	v4 := ParseTime(v)
	if v2 != 200 {
		t.Fatalf("ParseNode = %d, want 200", v2)
	}
	if v3 != 0 {
		t.Fatalf("ParseStep = %d, want 0", v3)
	}
	if v1 != (v4<<timeShift | v3) {
		t.Fatalf("ParseSortVal = %d, want %d", v1, v4<<timeShift|v3)
	}
	v5 := v4<<timeShift | (v2 << nodeShift) | v3
	if v5 != v {
		t.Fatalf("round-trip = %d, want %d", v5, v)
	}

	// Verify max node id (255) and max timestamp/step still keep bit 63 == 0.
	maxNode, err := NewUUID(MaxNodeMax())
	if err != nil {
		t.Fatal(err)
	}
	if MaxNodeMax() != 255 {
		t.Fatalf("MaxNodeMax = %d, want 255", MaxNodeMax())
	}
	if id := maxNode.Generate(); id > math.MaxInt64 || ParseNode(id) != 255 {
		t.Fatalf("max-node id=%d node=%d out of signed 63-bit range", id, ParseNode(id))
	}
	if askID := maxNode.AskStartID(); askID > math.MaxInt64 {
		t.Fatalf("AskStartID = %d exceeds math.MaxInt64", askID)
	}
	maxPossible := (timeMax << timeShift) | (nodeMax << nodeShift) | stepMax
	if maxPossible != math.MaxInt64 {
		t.Fatalf("max possible id = %#x, want %#x (full 63 bits)", maxPossible, uint64(math.MaxInt64))
	}
}
