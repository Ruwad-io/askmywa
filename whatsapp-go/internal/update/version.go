package update

import (
	"strconv"
	"strings"
)

// parse reads X.Y.Z or X.Y.Z-suffix. A version is also a folder name, so
// the suffix is limited to letters, digits, dots and dashes.
func parse(v string) (nums [3]int, suffix string, ok bool) {
	core, suffix, dashed := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	unsafe := func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '.' && r != '-'
	}
	if len(parts) != 3 || dashed && suffix == "" || strings.ContainsFunc(suffix, unsafe) {
		return nums, "", false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p != strconv.Itoa(n) {
			return nums, "", false
		}
		nums[i] = n
	}
	return nums, suffix, true
}

// Released reports whether v is the version of a release, unlike "dev" or
// "server".
func Released(v string) bool {
	_, _, ok := parse(v)
	return ok
}

// Newer reports whether version a comes after version b. 0.3.0-rc1 comes
// before 0.3.0. It is false when either is not a release.
func Newer(a, b string) bool {
	x, xs, okA := parse(a)
	y, ys, okB := parse(b)
	if !okA || !okB {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	switch {
	case xs == ys:
		return false
	case xs == "":
		return true
	case ys == "":
		return false
	}
	return xs > ys
}
