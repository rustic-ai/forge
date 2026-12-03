package lockedenv

import (
	"fmt"
	"regexp"
	"strings"
)

// Requirement is one entry of a lock file: a package pinned to an exact
// version, with its hashes.
type Requirement struct {
	// Name is the PEP 503 normalized package name.
	Name    string
	Version string
	// Text is the entry's lines as written, including hashes.
	Text string
}

var (
	// name, optional extras, "==" and an exact version.
	pinnedPattern  = regexp.MustCompile(`^([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(\[[A-Za-z0-9._,\s-]*\])?\s*==\s*([A-Za-z0-9.+!_-]+)$`)
	hashPattern    = regexp.MustCompile(`^--hash=(sha256|sha384|sha512):[0-9a-fA-F]+$`)
	nameNormalizer = regexp.MustCompile(`[-_.]+`)
)

// NormalizeName applies PEP 503 name normalization.
func NormalizeName(name string) string {
	return strings.ToLower(nameNormalizer.ReplaceAllString(name, "-"))
}

// ParseLock reads a lock file: a requirements file in which every entry is a
// package pinned with == and at least one --hash. Each entry starts on an
// unindented line; its hashes may follow on indented continuation lines.
// Comments and blank lines are allowed. Anything pip would treat as an
// instruction is rejected: option lines (--index-url, --extra-index-url,
// --find-links, -f, --trusted-host, -r, -c, -e, --no-binary and the rest),
// options other than --hash on an entry, URL, VCS and path requirements, and
// entries that aren't pinned to one exact version.
func ParseLock(data []byte) ([]Requirement, error) {
	var out []Requirement
	var current *Requirement
	continued := false // the previous line ended with a backslash
	flush := func() error {
		if current == nil {
			return nil
		}
		if !strings.Contains(current.Text, "--hash=") {
			return fmt.Errorf("lock entry %s has no hashes", current.Name)
		}
		current.Text = strings.TrimRight(current.Text, "\n") + "\n"
		out = append(out, *current)
		current = nil
		return nil
	}
	for number, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)
		lineNo := number + 1
		indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		if trimmed == "" {
			if continued {
				return nil, fmt.Errorf("lock line %d: a continued entry ends with a blank line", lineNo)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			if continued {
				return nil, fmt.Errorf("lock line %d: a continued entry ends with a comment", lineNo)
			}
			if !indented {
				if err := flush(); err != nil {
					return nil, err
				}
			}
			continue
		}
		body, nextContinued := strings.CutSuffix(trimmed, `\`)
		body = strings.TrimSpace(body)
		if indented || continued {
			// A continuation line may hold only hashes.
			if current == nil {
				return nil, fmt.Errorf("lock line %d: continuation without an entry: %s", lineNo, trimmed)
			}
			for _, token := range strings.Fields(body) {
				if !hashPattern.MatchString(token) {
					return nil, fmt.Errorf("lock line %d: only --hash options may follow an entry, found %q", lineNo, token)
				}
			}
			current.Text += line + "\n"
			continued = nextContinued
			continue
		}
		if err := flush(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(body, "-") {
			return nil, fmt.Errorf("lock line %d: options aren't allowed in a lock: %s", lineNo, trimmed)
		}
		requirement, err := parseEntry(body)
		if err != nil {
			return nil, fmt.Errorf("lock line %d: %w", lineNo, err)
		}
		requirement.Text = line + "\n"
		current = &requirement
		continued = nextContinued
	}
	if continued {
		return nil, fmt.Errorf("lock ends with a continued line")
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateLock checks that data is a lock ParseLock accepts.
func ValidateLock(data []byte) error {
	_, err := ParseLock(data)
	return err
}

// parseEntry reads "name[extras]==version [; marker] [--hash=...]...".
func parseEntry(body string) (Requirement, error) {
	var hashes []string
	var rest []string
	for _, token := range strings.Fields(body) {
		if strings.HasPrefix(token, "-") {
			if !hashPattern.MatchString(token) {
				return Requirement{}, fmt.Errorf("only --hash options are allowed on an entry, found %q", token)
			}
			hashes = append(hashes, token)
			continue
		}
		if len(hashes) > 0 {
			return Requirement{}, fmt.Errorf("unexpected %q after the hashes of %q", token, body)
		}
		rest = append(rest, token)
	}
	spec := strings.Join(rest, " ")
	requirement, marker, _ := strings.Cut(spec, ";")
	requirement = strings.TrimSpace(requirement)
	if strings.Contains(requirement, "@") || strings.Contains(requirement, "://") ||
		strings.ContainsAny(requirement, `/\`) {
		return Requirement{}, fmt.Errorf("URL, VCS and path requirements aren't allowed in a lock: %s", requirement)
	}
	if strings.Contains(marker, "://") {
		return Requirement{}, fmt.Errorf("unexpected URL in the marker of %s", requirement)
	}
	match := pinnedPattern.FindStringSubmatch(requirement)
	if match == nil {
		return Requirement{}, fmt.Errorf("%q is not pinned to one version with ==", requirement)
	}
	return Requirement{Name: NormalizeName(match[1]), Version: match[3]}, nil
}
