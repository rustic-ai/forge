package version

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var semverPattern = regexp.MustCompile(`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)

// gitDescribeSuffix matches the "-<commits>-g<sha>[-dirty]" that `git
// describe` adds to a development build's version.
var gitDescribeSuffix = regexp.MustCompile(`^(\d+)-g[0-9a-f]+(-dirty)?$`)

// semver is a parsed semantic version.
type semver struct {
	major, minor, patch int
	pre                 string
}

func parseSemver(value string) (semver, error) {
	m := semverPattern.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return semver{}, fmt.Errorf("%q is not a semantic version (MAJOR.MINOR.PATCH)", value)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	return semver{major: major, minor: minor, patch: patch, pre: m[4]}, nil
}

// ValidVersion reports whether value is a semantic version.
func ValidVersion(value string) bool {
	_, err := parseSemver(value)
	return err == nil
}

func (v semver) compare(o semver) int {
	for _, pair := range [][2]int{{v.major, o.major}, {v.minor, o.minor}, {v.patch, o.patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.pre == o.pre:
		return 0
	case v.pre == "":
		return 1
	case o.pre == "":
		return -1
	}
	return comparePrerelease(v.pre, o.pre)
}

func comparePrerelease(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(left) && i < len(right); i++ {
		ln, lerr := strconv.Atoi(left[i])
		rn, rerr := strconv.Atoi(right[i])
		switch {
		case lerr == nil && rerr == nil:
			if ln != rn {
				if ln < rn {
					return -1
				}
				return 1
			}
		case lerr == nil:
			return -1
		case rerr == nil:
			return 1
		default:
			if c := strings.Compare(left[i], right[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(left) < len(right):
		return -1
	case len(left) > len(right):
		return 1
	}
	return 0
}

// CompareVersions compares two semantic versions: -1, 0 or 1. Invalid
// versions compare as strings.
func CompareVersions(a, b string) int {
	va, errA := parseSemver(a)
	vb, errB := parseSemver(b)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	return va.compare(vb)
}

// runningVersion parses the running Forge's version. A development build
// versioned by `git describe` (v0.8.2-6-g13c756d) is newer than its tag, so
// it is treated as the next patch release. It returns ok=false for versions
// that can't be compared, such as "dev".
func runningVersion(value string) (semver, bool) {
	v, err := parseSemver(value)
	if err != nil {
		return semver{}, false
	}
	if v.pre != "" && gitDescribeSuffix.MatchString(v.pre) {
		v.pre = ""
		v.patch++
	}
	return v, true
}

// EngineSatisfied reports whether running, the version of an engine such as
// Forge, satisfies constraint (">=0.9.0" or ">=0.9.0 <1.0.0"). An empty
// constraint, or a running version that can't be compared (a "dev" build),
// is satisfied. An unparseable constraint is an error.
func EngineSatisfied(constraint, running string) (bool, error) {
	constraint = strings.TrimSpace(constraint)
	if constraint == "" {
		return true, nil
	}
	if err := validRange(constraint); err != nil {
		return false, err
	}
	version, ok := runningVersion(running)
	if !ok {
		return true, nil
	}
	return checkRange(version, constraint)
}

// AppVersionSatisfies reports whether an app's version satisfies constraint
// (">=2.1.0 <3.0.0"), for one app's dependency on another
// (guild-dependencies.md). Unlike EngineSatisfied it is strict: a version that
// can't be parsed doesn't satisfy a range, and a prerelease satisfies it only
// when a comparator in it names a prerelease of the same MAJOR.MINOR.PATCH
// (npm's rule): 3.0.0-rc.1 doesn't satisfy ">=2.1.0 <3.0.0", and does satisfy
// ">=3.0.0-rc.0". An empty constraint is satisfied; an unparseable one is an
// error.
func AppVersionSatisfies(constraint, appVersion string) (bool, error) {
	constraint = strings.TrimSpace(constraint)
	if constraint == "" {
		return true, nil
	}
	if err := validRange(constraint); err != nil {
		return false, err
	}
	v, err := parseSemver(appVersion)
	if err != nil {
		return false, nil
	}
	if v.pre != "" && !rangeNamesPrereleaseOf(constraint, v) {
		return false, nil
	}
	return checkRange(v, constraint)
}

// rangeNamesPrereleaseOf reports whether a comparator of constraint names a
// prerelease of v's MAJOR.MINOR.PATCH.
func rangeNamesPrereleaseOf(constraint string, v semver) bool {
	for _, field := range strings.Fields(constraint) {
		target, err := parseSemver(strings.TrimLeft(field, "<>="))
		if err != nil {
			continue
		}
		if target.pre != "" && target.major == v.major && target.minor == v.minor && target.patch == v.patch {
			return true
		}
	}
	return false
}

// checkRange reports whether version satisfies a range such as ">=0.8.3" or
// ">=0.8.3 <0.9.0". Comparators separated by spaces must all hold.
func checkRange(version semver, constraint string) (bool, error) {
	fields := strings.Fields(constraint)
	if len(fields) == 0 {
		return false, fmt.Errorf("empty version range")
	}
	for _, field := range fields {
		op := ""
		for _, candidate := range []string{">=", "<=", ">", "<", "="} {
			if strings.HasPrefix(field, candidate) {
				op = candidate
				break
			}
		}
		target, err := parseSemver(strings.TrimPrefix(field, op))
		if err != nil {
			return false, fmt.Errorf("version range %q: %w", constraint, err)
		}
		c := version.compare(target)
		ok := false
		switch op {
		case ">=":
			ok = c >= 0
		case "<=":
			ok = c <= 0
		case ">":
			ok = c > 0
		case "<":
			ok = c < 0
		default:
			ok = c == 0
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// validRange reports an error if constraint can't be parsed.
func validRange(constraint string) error {
	_, err := checkRange(semver{}, constraint)
	return err
}

// NodeForgeVersionAccepted reports whether a server running server accepts a node running node:
// nodes run the same Forge as their servers or a newer one (compatibility-policy.md, "Nodes and
// servers"). A node that sends no version predates the rule and is refused. A development build
// counts as the release after its tag, as in runningVersion. A version that can't be compared,
// such as "dev", is accepted, as EngineSatisfied accepts it.
func NodeForgeVersionAccepted(node, server string) bool {
	if strings.TrimSpace(node) == "" {
		return false
	}
	n, okNode := runningVersion(node)
	s, okServer := runningVersion(server)
	if !okNode || !okServer {
		return true
	}
	return n.compare(s) >= 0
}

// ValidRange reports an error if constraint (">=0.9.0" or ">=0.9.0 <1.0.0")
// can't be parsed.
func ValidRange(constraint string) error {
	return validRange(constraint)
}

// lowerBounds returns the comparators of constraint that bound it from below:
// ">=", ">" and "=" (a bare version is "=").
func lowerBounds(constraint string) []struct {
	op    string
	bound semver
} {
	var out []struct {
		op    string
		bound semver
	}
	for _, field := range strings.Fields(constraint) {
		if strings.HasPrefix(field, "<") {
			continue
		}
		op := "="
		for _, candidate := range []string{">=", ">", "="} {
			if strings.HasPrefix(field, candidate) {
				op = candidate
				break
			}
		}
		bound, err := parseSemver(strings.TrimPrefix(field, op))
		if err != nil {
			continue
		}
		out = append(out, struct {
			op    string
			bound semver
		}{op, bound})
	}
	return out
}

// RangeRequires reports whether every version constraint accepts is at least
// floor: one of its lower bounds is floor or above. An empty constraint
// requires nothing.
func RangeRequires(constraint, floor string) bool {
	want, err := parseSemver(floor)
	if err != nil {
		return false
	}
	for _, lower := range lowerBounds(constraint) {
		if lower.bound.compare(want) >= 0 {
			return true
		}
	}
	return false
}

// RaiseFloor returns constraint changed so that it requires at least floor
// (compatibility-policy.md, "Package and catalog fields"). A range that
// already does is kept as it is. Otherwise ">=floor" replaces every lower
// bound below it, and upper bounds are kept.
func RaiseFloor(constraint, floor string) string {
	constraint = strings.TrimSpace(constraint)
	if RangeRequires(constraint, floor) {
		return constraint
	}
	want, err := parseSemver(floor)
	if err != nil {
		return constraint
	}
	kept := []string{">=" + strings.TrimPrefix(strings.TrimSpace(floor), "v")}
	for _, field := range strings.Fields(constraint) {
		if strings.HasPrefix(field, "<") {
			kept = append(kept, field)
			continue
		}
		op := "="
		for _, candidate := range []string{">=", ">", "="} {
			if strings.HasPrefix(field, candidate) {
				op = candidate
				break
			}
		}
		bound, err := parseSemver(strings.TrimPrefix(field, op))
		if err != nil {
			continue
		}
		if bound.compare(want) > 0 && op != "=" {
			kept = append(kept, field)
		}
	}
	return strings.Join(kept, " ")
}
