package app

import (
	"regexp"

	"github.com/rustic-ai/forge/forge-go/version"
)

// appVersionPattern is the form an app's own version must take: plain
// MAJOR.MINOR.PATCH with an optional prerelease. No "v", build metadata or
// spaces, so one version has one spelling (it names the install and its
// folder).
var appVersionPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// ValidAppVersion reports whether value is a canonical app version.
func ValidAppVersion(value string) bool {
	return appVersionPattern.MatchString(value)
}

// ValidVersion reports whether value is a semantic version.
func ValidVersion(value string) bool { return version.ValidVersion(value) }

// CompareVersions compares two semantic versions: -1, 0 or 1. Invalid
// versions compare as strings.
func CompareVersions(a, b string) int { return version.CompareVersions(a, b) }

// EngineSatisfied reports whether running, the version of an engine such as
// Forge, satisfies constraint (">=0.9.0" or ">=0.9.0 <1.0.0"). An empty
// constraint, or a running version that can't be compared (a "dev" build),
// is satisfied. An unparseable constraint is an error.
func EngineSatisfied(constraint, running string) (bool, error) {
	return version.EngineSatisfied(constraint, running)
}

// AppVersionSatisfies reports whether appVersion satisfies constraint,
// strictly: see version.AppVersionSatisfies.
func AppVersionSatisfies(constraint, appVersion string) (bool, error) {
	return version.AppVersionSatisfies(constraint, appVersion)
}

// NodeForgeVersionAccepted reports whether a server running server accepts a node running node:
// nodes run the same Forge as their servers or a newer one (compatibility-policy.md, "Nodes and
// servers"). See version.NodeForgeVersionAccepted.
func NodeForgeVersionAccepted(node, server string) bool {
	return version.NodeForgeVersionAccepted(node, server)
}

// validRange reports an error if constraint can't be parsed.
func validRange(constraint string) error { return version.ValidRange(constraint) }
