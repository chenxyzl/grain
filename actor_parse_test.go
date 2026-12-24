package grain

import (
	"testing"
)

var validParseCases = []struct {
	in                       string
	typ, kind, name, address string
}{
	{"cluster/player/1234567890123456789", "cluster", "player", "1234567890123456789", ""},
	{"direct/local/484024768387878912@10.10.108.145:50685", "direct", "local", "484024768387878912", "10.10.108.145:50685"},
	{"direct/write_stream/192.168.1.44:41234@192.168.1.43:39001", "direct", "write_stream", "192.168.1.44:41234", "192.168.1.43:39001"},
	{"direct/reply/72057594037928034@10.0.0.7:5001", "direct", "reply", "72057594037928034", "10.0.0.7:5001"},
	{"cluster/room/room-abc-def", "cluster", "room", "room-abc-def", ""},
}

var invalidParseCases = []string{
	"", "/", "//", "///", "@", "garbage", "a/b", "a/b/c/d", "a//c", "/b/c", "a/b/",
	"a/b/c@", "a/b/@d", "a/b/@", "x/y/z@w@v", "a/b/c@d@", "a/b/c@@d",
	"cluster//name", "/kind/name", "a/b/c/d/e", "@/@/@",
}

func TestParseCacheValidAndInvalid(t *testing.T) {
	for _, tc := range validParseCases {
		gT, gK, gN, gA := parseCache(tc.in)
		if gT != tc.typ || gK != tc.kind || gN != tc.name || gA != tc.address {
			t.Errorf("parseCache(%q) = (%q,%q,%q,%q), want (%q,%q,%q,%q)",
				tc.in, gT, gK, gN, gA, tc.typ, tc.kind, tc.name, tc.address)
		}
	}
	for _, in := range invalidParseCases {
		gT, gK, gN, gA := parseCache(in)
		if gT != "" || gK != "" || gN != "" || gA != "" {
			t.Errorf("parseCache(%q) = (%q,%q,%q,%q), want all empty", in, gT, gK, gN, gA)
		}
	}
}

// Results must be substrings of the input, making the parse allocation-free.
func TestParseCacheAllocatesNothing(t *testing.T) {
	allocs := testing.AllocsPerRun(200, func() {
		for _, tc := range validParseCases {
			parseCache(tc.in)
		}
		for _, s := range invalidParseCases {
			parseCache(s)
		}
	})
	if allocs != 0 {
		t.Errorf("parseCache allocates %v times per run, want 0", allocs)
	}
}

func BenchmarkParseCache(b *testing.B) {
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		parseCache(validParseCases[i%len(validParseCases)].in)
	}
}
