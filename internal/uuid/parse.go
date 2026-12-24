package uuid

// ParseSortVal returns the id with its node bits removed.
func ParseSortVal(id uint64) uint64 {
	return ((id >> timeShift) << timeShift) | (id & stepMax)
}

func ParseTime(id uint64) uint64 {
	return (id >> timeShift) & timeMax
}

func ParseNode(id uint64) uint64 {
	return (id >> nodeShift) & nodeMax
}

func ParseStep(id uint64) uint64 {
	return id & stepMax
}
