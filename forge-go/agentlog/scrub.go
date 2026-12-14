package agentlog

import (
	"regexp"
	"strings"
)

// The secret-like strings a node removes from an agent's lines before they leave it: the secret
// rules of Studio's report scrubber (rustic-ui src/chat-failure-report.ts), in RE2. Two of Studio's
// patterns use lookaround, which RE2 lacks, so those are checked by hand here; both sides are
// tested against testdata/scrub_vectors.json. Paths and email addresses are the report's to
// remove, not the node's: in a path or URL the long-token rule judges each segment alone, so a
// line keeps its paths (readable-lines-and-package-mismatch.md, "The node's scrubber keeps paths
// and URLs").

const secretName = `[A-Za-z0-9_.-]*(?:key|token|secret|password|passwd|pwd|credentials?|auth|authorization|cookie|session_?id|signature|sig)`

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

// scrubTokens is the long-token rule. A path or URL is judged by segment (scrubPath); the rest of
// the text, and a path-like word that is really a base64 token, by scrubWords.
func scrubTokens(text string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(text); i++ {
		if (i > 0 && !pathStartBoundary(text[i-1])) || !pathStartPattern.MatchString(text[i:]) {
			continue
		}
		// A word that matches the token rule whole, with a '+' or padding, is a token that starts
		// with '/', such as a standard base64 secret or an AWS secret key.
		if end, ok := tokenAt(text, i); ok && (strings.Contains(text[i:end], "+") || text[end-1] == '=') {
			i = end - 1
			continue
		}
		end := i
		for end < len(text) && !pathEnd(text[end]) {
			end++
		}
		out.WriteString(scrubWords(text[last:i]))
		out.WriteString(scrubPath(text[i:end]))
		last = end
		i = end - 1
	}
	out.WriteString(scrubWords(text[last:]))
	return out.String()
}

// pathStartPattern is where a path or URL starts: '/', '~/', './' or '../'; an RFC 3986 scheme
// followed by '//'; or an ipc:, unix: or file: address.
var pathStartPattern = regexp.MustCompile(`^(?i:/|~/|\.\.?/|[a-z][a-z0-9+.-]*://|(?:ipc|unix|file):)`)

// pathStartBoundary is a character a path or URL can follow: one that can't be part of a token.
// '>' ends a placeholder, as in "<forge-home>/envs".
func pathStartBoundary(c byte) bool {
	return isSpace(c) || isQuote(c) || strings.IndexByte("([<>=:,", c) >= 0
}

// pathEnd is a character that ends a path or URL.
func pathEnd(c byte) bool { return isSpace(c) || isQuote(c) || c == ')' || c == ']' || c == '>' }

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isQuote(c byte) bool { return c == '"' || c == '\'' || c == '`' }

// scrubPath judges each segment of a path or URL's path part alone, and its query or fragment
// whole, as a value.
func scrubPath(path string) string {
	rest := ""
	if q := strings.IndexAny(path, "?#"); q >= 0 {
		path, rest = path[:q], path[q:]
	}
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = scrubWords(segment)
	}
	return strings.Join(segments, "/") + scrubWords(rest)
}

// tokenAt reports where a token starting at start ends, if the long-token rule takes one there.
func tokenAt(text string, start int) (int, bool) {
	loc := tokenAtPattern.FindStringIndex(text[start:])
	if loc == nil {
		return 0, false
	}
	return tokenEnd(text, start, start+loc[1])
}

var tokenAtPattern = regexp.MustCompile(`^` + tokenPattern.String())

// tokenEnd applies the long-token rule's conditions to a match of tokenPattern: not inside a
// longer word, mixing letters and digits. It returns the match's end.
func tokenEnd(text string, start, end int) (int, bool) {
	// Padding followed by a word character is given back, as the backtracking match does.
	for end > start && text[end-1] == '=' && end < len(text) && tokenBoundary(text[end]) {
		end--
	}
	if (start > 0 && tokenBoundary(text[start-1])) || (end < len(text) && tokenBoundary(text[end])) {
		return 0, false
	}
	run := start
	for run < len(text) && tokenChar(text[run]) {
		run++
	}
	return end, strings.ContainsAny(text[start:run], "0123456789") && containsLetter(text[start:run])
}

// scrubWords is Studio's long-token rule: a run of at least 24 token characters, with up to two
// dotted parts and base64 padding, not inside a longer word, that mixes letters and digits.
func scrubWords(text string) string {
	var out strings.Builder
	last, pos := 0, 0
	for pos < len(text) {
		loc := tokenPattern.FindStringIndex(text[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		end, ok := tokenEnd(text, start, pos+loc[1])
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
