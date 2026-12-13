package agentlog

import (
	"regexp"
	"strings"
)

// The secret-like strings a node removes from an agent's lines before they leave it: the secret
// rules of Studio's report scrubber (rustic-ui src/chat-failure-report.ts), in RE2. Two of Studio's
// patterns use lookaround, which RE2 lacks, so those are checked by hand here; both sides are
// tested against testdata/scrub_vectors.json. Paths and email addresses are the report's to
// remove, not the node's.

const secretName = `[A-Za-z0-9_.-]*(?:key|token|secret|password|passwd|pwd|credentials?|auth|authorization|cookie|session_?id|signature)`

var (
	bearerPattern  = regexp.MustCompile(`\b(Bearer|bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	urlCredPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^\s/@:]+(?::[^\s/@]+)?@`)
	namedPattern   = regexp.MustCompile(`(?i)\b(` + secretName + `)(["']?\s*[=:]\s*)(["']?)([^\s"',;&]+)`)
	hexPattern     = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
	tokenPattern   = regexp.MustCompile(`[A-Za-z0-9+/_-]{24,}(?:\.[A-Za-z0-9+/_-]{8,}){0,2}={0,2}`)
)

// Scrub removes secret-like strings from text.
func Scrub(text string) string {
	text = bearerPattern.ReplaceAllString(text, "$1 <secret>")
	text = urlCredPattern.ReplaceAllString(text, "$1<secret>@")
	text = scrubNamed(text)
	text = hexPattern.ReplaceAllString(text, "<secret>")
	return scrubTokens(text)
}

// scrubNamed is `\b(NAME)(["']?\s*[=:]\s*)(["']?)(?!<)[^\s"',;&]+\3`: the value is replaced
// unless it is already a placeholder, and an opening quote needs its closing one.
func scrubNamed(text string) string {
	var out strings.Builder
	last := 0
	for _, m := range namedPattern.FindAllStringSubmatchIndex(text, -1) {
		quote := text[m[6]:m[7]]
		valueStart, valueEnd := m[8], m[9]
		if strings.HasPrefix(text[valueStart:valueEnd], "<") {
			continue
		}
		if quote != "" && !strings.HasPrefix(text[valueEnd:], quote) {
			continue
		}
		out.WriteString(text[last:valueStart])
		out.WriteString("<secret>")
		last = valueEnd
	}
	out.WriteString(text[last:])
	return out.String()
}

func tokenBoundary(c byte) bool {
	return c == '_' || c == '/' || c == '+' || c == '-' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func tokenChar(c byte) bool { return tokenBoundary(c) || c == '.' }

// scrubTokens is Studio's long-token rule: a run of at least 24 token characters, with up to two
// dotted parts and base64 padding, not inside a longer word, that mixes letters and digits.
func scrubTokens(text string) string {
	var out strings.Builder
	last, pos := 0, 0
	for pos < len(text) {
		loc := tokenPattern.FindStringIndex(text[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		// Padding followed by a word character is given back, as the backtracking match does.
		for end > start && text[end-1] == '=' && end < len(text) && tokenBoundary(text[end]) {
			end--
		}
		ok := (start == 0 || !tokenBoundary(text[start-1])) && (end == len(text) || !tokenBoundary(text[end]))
		if ok {
			run := start
			for run < len(text) && tokenChar(text[run]) {
				run++
			}
			ok = strings.ContainsAny(text[start:run], "0123456789") && containsLetter(text[start:run])
		}
		if !ok {
			pos = start + 1
			continue
		}
		out.WriteString(text[last:start])
		out.WriteString("<secret>")
		last, pos = end, end
	}
	out.WriteString(text[last:])
	return out.String()
}

func containsLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}
