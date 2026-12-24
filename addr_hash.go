package grain

// FNV-1a 32-bit constants, matching hash/fnv's New32a.
const (
	fnvOffsetBasis32 uint32 = 2166136261
	fnvPrime32       uint32 = 16777619
)

// fnv32aStart/fnv32aAdd split FNV-1a at a resume point, so a fixed prefix can be hashed once
// and continued per candidate. Must stay bit-identical to hash/fnv.New32a: the score decides
// grain ownership, so a silent change re-shards the cluster.
func fnv32aStart(s string) uint32 {
	return fnv32aAdd(fnvOffsetBasis32, s)
}

func fnv32aAdd(h uint32, s string) uint32 {
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= fnvPrime32
	}
	return h
}

// fmix32 is murmur3's finalizer. Rendezvous takes the argmax, so it needs well-mixed high
// bits, and FNV-1a's are weak and correlated across inputs sharing a prefix. Bijective, so
// it adds no ties.
func fmix32(h uint32) uint32 {
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	h *= 0xc2b2ae35
	h ^= h >> 16
	return h
}

// resolveAddressFromAddrs picks the owning address among pre-filtered candidate addresses
// (all non-empty and hosting the target kind) by rendezvous hashing.
func resolveAddressFromAddrs(addrs []string, name string) string {
	switch len(addrs) {
	case 0:
		return ""
	case 1:
		return addrs[0]
	}
	nameHash := fnv32aStart(name)
	var maxScore uint32
	var maxAddr string
	for _, addr := range addrs {
		score := fmix32(fnv32aAdd(nameHash, addr))
		if score > maxScore || (score == maxScore && (maxAddr == "" || addr < maxAddr)) {
			maxScore = score
			maxAddr = addr
		}
	}
	return maxAddr
}
