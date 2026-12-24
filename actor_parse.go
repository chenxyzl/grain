package grain

import (
	"strings"
)

// parseCache splits "type/kind/name@directAddr" into those four parts. directAddr is "" when
// absent, and all four are "" if fullPath is malformed (wrong number of '/' or multiple '@').
// Every result is a substring of fullPath, allocating nothing.
func parseCache(fullPath string) (typ, kind, name, directAddr string) {
	i := strings.IndexByte(fullPath, '/')
	if i <= 0 {
		return "", "", "", ""
	}
	rest := fullPath[i+1:]
	j := strings.IndexByte(rest, '/')
	if j <= 0 {
		return "", "", "", ""
	}
	name = rest[j+1:]
	if strings.IndexByte(name, '/') >= 0 {
		return "", "", "", ""
	}
	typ, kind = fullPath[:i], rest[:j]
	if strings.IndexByte(typ, '@') >= 0 || strings.IndexByte(kind, '@') >= 0 {
		return "", "", "", ""
	}
	if k := strings.IndexByte(name, '@'); k >= 0 {
		directAddr = name[k+1:]
		name = name[:k]
		if directAddr == "" || strings.IndexByte(directAddr, '@') >= 0 {
			return "", "", "", ""
		}
	}
	if name == "" {
		return "", "", "", ""
	}
	return typ, kind, name, directAddr
}
