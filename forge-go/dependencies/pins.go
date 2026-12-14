package dependencies

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/rustic-ai/forge/forge-go/lockedenv"
)

// LockPins is what an agent's lock pins, read by the caller (lockedenv.ReadLock)
// so Resolve stays free of I/O: each package's version, by its PEP 503 name
// (implementation-version-per-launch.md, "What fits"). A nil *LockPins is an
// agent without a lock: no ForgeLock, a lock an override dropped, or a runtime
// other than uvx. Such an agent gets the profile's saved version.
type LockPins struct {
	// App and Version name the app version whose lock this is; File is the
	// lock's path in its package.
	App, Version, File string
	pins               map[string][]string
}

// NewLockPins reads the pins of a parsed lock.
func NewLockPins(app, appVersion, file string, requirements []lockedenv.Requirement) *LockPins {
	pins := &LockPins{App: app, Version: appVersion, File: file, pins: map[string][]string{}}
	for _, requirement := range requirements {
		name := lockedenv.NormalizeName(requirement.Name)
		pins.pins[name] = append(pins.pins[name], requirement.Version)
	}
	return pins
}

// Holds reports whether the lock pins a package of that name, normalized.
func (l *LockPins) Holds(name string) bool {
	if l == nil {
		return false
	}
	return len(l.pins[lockedenv.NormalizeName(name)]) > 0
}

// packageFit is how an implementation's package compares with a lock.
type packageFit int

const (
	// packageNotHeld: no package, or one the lock doesn't pin. Only the
	// profile's saved version fits then.
	packageNotHeld packageFit = iota
	// packageMatches: the lock pins the package at the same version.
	packageMatches
	// packageDiffers: the lock pins it at another version, pins it twice,
	// or the implementation's pin isn't one exact version.
	packageDiffers
)

// fitPackage compares an implementation's package with the lock. Names are
// compared PEP 503 normalized and versions as PEP 440 exact versions; extras
// are not compared, since a lock line never carries them and the build
// installs them constrained by the lock.
func (l *LockPins) fitPackage(pkg string) (packageFit, string) {
	pkg = strings.TrimSpace(pkg)
	if pkg == "" {
		return packageNotHeld, ""
	}
	name, pinned, exact := parsePackagePin(pkg)
	if l == nil || !l.Holds(name) {
		return packageNotHeld, ""
	}
	locked := l.pins[lockedenv.NormalizeName(name)]
	if len(locked) > 1 {
		return packageDiffers, fmt.Sprintf("the lock pins %s more than once", lockedenv.NormalizeName(name))
	}
	if !exact {
		return packageDiffers, fmt.Sprintf("%s isn't pinned to one exact version", pkg)
	}
	want, wantOK := CanonicalVersion(pinned)
	have, haveOK := CanonicalVersion(locked[0])
	if !wantOK || !haveOK || want != have {
		return packageDiffers, fmt.Sprintf("the lock pins %s==%s, not %s", lockedenv.NormalizeName(name), locked[0], pinned)
	}
	return packageMatches, ""
}

// pinPattern reads "name[extras] == version": the version is everything after
// the one "==", which must not be "===" or a wildcard to be exact.
var pinPattern = regexp.MustCompile(`^\s*([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(\[[^\]]*\])?\s*(===|==)\s*(\S+)\s*$`)

// parsePackagePin reads an implementation's package: its name and pinned
// version, and whether the pin is one exact version.
func parsePackagePin(pkg string) (name, pinned string, exact bool) {
	match := pinPattern.FindStringSubmatch(pkg)
	if match == nil {
		// Not a pin: the name is what comes before extras, a specifier or
		// a marker.
		name := strings.TrimSpace(pkg)
		if end := strings.IndexAny(name, "[<>=!~;@ ("); end >= 0 {
			name = strings.TrimSpace(name[:end])
		}
		return name, "", false
	}
	name, operator, pinned := match[1], match[3], match[4]
	if operator != "==" || strings.Contains(pinned, "*") {
		return name, pinned, false
	}
	return name, pinned, true
}

// pep440Pattern is the version scheme's regular expression (PEP 440,
// appendix B), case-insensitive.
var pep440Pattern = regexp.MustCompile(`(?i)^\s*v?` +
	`(?:(\d+)!)?` + // epoch
	`(\d+(?:\.\d+)*)` + // release
	`(?:[-_.]?(a|b|c|rc|alpha|beta|pre|preview)[-_.]?(\d+)?)?` + // pre-release
	`(?:-(\d+)|[-_.]?(post|rev|r)[-_.]?(\d+)?)?` + // post-release
	`(?:[-_.]?(dev)[-_.]?(\d+)?)?` + // development release
	`(?:\+([a-z0-9]+(?:[-_.][a-z0-9]+)*))?\s*$`) // local version

var localSeparators = regexp.MustCompile(`[-_]`)

// CanonicalVersion is a PEP 440 version in its normal form, with the
// release's trailing zeros dropped, so that two versions are equal when their
// forms are: 1.6 and 1.6.0, v1.6.1 and 1.6.1, 1.0a1 and 1.0.0-alpha.1. ok is
// false for a string that isn't a PEP 440 version.
func CanonicalVersion(text string) (string, bool) {
	match := pep440Pattern.FindStringSubmatch(text)
	if match == nil {
		return "", false
	}
	number := func(digits string) string {
		if digits == "" {
			return "0"
		}
		n, err := strconv.ParseUint(digits, 10, 64)
		if err != nil {
			return strings.TrimLeft(digits, "0")
		}
		return strconv.FormatUint(n, 10)
	}
	var b strings.Builder
	if epoch := match[1]; epoch != "" && number(epoch) != "0" {
		b.WriteString(number(epoch) + "!")
	}
	release := strings.Split(match[2], ".")
	for i := range release {
		release[i] = number(release[i])
	}
	for len(release) > 1 && release[len(release)-1] == "0" {
		release = release[:len(release)-1]
	}
	b.WriteString(strings.Join(release, "."))
	if pre := strings.ToLower(match[3]); pre != "" {
		switch pre {
		case "alpha":
			pre = "a"
		case "beta":
			pre = "b"
		case "c", "pre", "preview":
			pre = "rc"
		}
		b.WriteString(pre + number(match[4]))
	}
	switch {
	case match[5] != "":
		b.WriteString(".post" + number(match[5]))
	case match[6] != "":
		b.WriteString(".post" + number(match[7]))
	}
	if match[8] != "" {
		b.WriteString(".dev" + number(match[9]))
	}
	if local := match[10]; local != "" {
		b.WriteString("+" + strings.ToLower(localSeparators.ReplaceAllString(local, ".")))
	}
	return b.String(), true
}
