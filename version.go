package main

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
)

type version struct{ major, minor, patch int }

var versionRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)

// parseVersion accepts only X.Y.Z, which also keeps versions safe to use in paths and URLs.
func parseVersion(s string) (version, error) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return version{}, fmt.Errorf("invalid version %q: write it like 0.0.23", s)
	}
	var n [3]int
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}
	return version{n[0], n[1], n[2]}, nil
}

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch) }

// newestFirst orders versions for slices.SortFunc.
func newestFirst(a, b version) int {
	return cmp.Or(cmp.Compare(b.major, a.major), cmp.Compare(b.minor, a.minor), cmp.Compare(b.patch, a.patch))
}
