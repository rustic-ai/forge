// Package agentlog keeps a node's recent lines for each launch it runs, for the agent log endpoint
// (launch-verdicts-and-agent-status.md, "Logs for one agent"): the agent's output and the node's
// own lines about the launch, scrubbed of secrets before they are kept.
package agentlog

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// Capacity is how many lines a launch's ring keeps: the newest.
	Capacity = 500
	// Retention is how long a launch's ring is kept after the launch ends.
	Retention = time.Hour
	// maxLine bounds one line; a longer one is cut.
	maxLine = 8 * 1024
)

// Sources of a line.
const (
	SourceStdout = "agent_stdout"
	SourceStderr = "agent_stderr"
	// SourceForge is the node's own line about the launch: a failure, a preparation's outcome.
	SourceForge = "forge"
)

// Key names one launch of one agent.
type Key struct {
	GuildID  string
	AgentID  string
	LaunchID string
}

// Line is one kept line.
type Line struct {
	At     time.Time `json:"at"`
	Source string    `json:"source"`
	Text   string    `json:"text"`
}

type ring struct {
	lines    []Line // oldest first, at most Capacity
	dropped  int    // lines pushed out of the ring
	secrets  []string
	ended    time.Time
	lastSeen time.Time
}

// Book holds every launch's ring on a node.
type Book struct {
	mu    sync.Mutex
	rings map[Key]*ring
	now   func() time.Time
}

// NewBook returns an empty book.
func NewBook() *Book { return &Book{rings: map[Key]*ring{}, now: time.Now} }

// Default is the node's book: its supervisors and its control handler write to it, and the
// handler answers log requests from it.
var Default = NewBook()

func (b *Book) ringLocked(key Key) *ring {
	r, ok := b.rings[key]
	if !ok {
		r = &ring{}
		b.rings[key] = r
	}
	return r
}

// SetSecrets records the secret values the node injected into a launch; every later line has them
// removed.
func (b *Book) SetSecrets(key Key, values []string) {
	kept := make([]string, 0, len(values))
	for _, v := range values {
		// Lines have the launch's ids named before its secrets are removed, so a value is matched
		// in the same form; a value that is only an id is not a secret.
		v = nameIDs(v, key)
		if len(v) >= minSecretLength && v != ChatIDPlaceholder && v != AgentIDPlaceholder {
			kept = append(kept, v)
		}
	}
	// Longest first, so a value containing another is removed whole.
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ringLocked(key).secrets = kept
}

// Append keeps one line of a launch, scrubbed. A launch with no id keeps nothing.
func (b *Book) Append(key Key, source, text string) {
	if key.LaunchID == "" || key.GuildID == "" || key.AgentID == "" {
		return
	}
	if len(text) > maxLine {
		text = text[:maxLine]
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.sweepLocked(now)
	r := b.ringLocked(key)
	line := Line{At: now.UTC(), Source: source, Text: Scrub(RemoveValues(nameIDs(text, key), r.secrets))}
	r.lines = append(r.lines, line)
	if over := len(r.lines) - Capacity; over > 0 {
		r.lines = append([]Line(nil), r.lines[over:]...)
		r.dropped += over
	}
	r.lastSeen = now
}

// AppendText keeps each line of a multi-line text, such as a tool's output.
func (b *Book) AppendText(key Key, source, text string) {
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		b.Append(key, source, strings.TrimRight(line, "\r"))
	}
}

// End starts a launch's retention. Ending a launch twice keeps the first end.
func (b *Book) End(key Key) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r, ok := b.rings[key]; ok && r.ended.IsZero() {
		r.ended = b.now()
	}
}

// Writer returns a function that keeps lines of one launch from one source.
func (b *Book) Writer(key Key, source string) func(string) {
	return func(text string) { b.Append(key, source, text) }
}

// Result is a launch's lines as a log request returns them.
type Result struct {
	LaunchID string `json:"launch_id"`
	Lines    []Line `json:"lines"`
	// Dropped counts older lines no longer kept.
	Dropped int  `json:"dropped,omitempty"`
	Ended   bool `json:"ended,omitempty"`
}

// Lines returns up to limit of a launch's newest lines, oldest first. Without a launch id it
// answers for the agent's most recent launch in the book. found is false when the book holds no
// ring for it (never run here, or past retention).
func (b *Book) Lines(key Key, limit int) (Result, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweepLocked(b.now())
	if key.LaunchID == "" {
		var latest time.Time
		for k, r := range b.rings {
			if k.GuildID == key.GuildID && k.AgentID == key.AgentID && r.lastSeen.After(latest) {
				latest, key.LaunchID = r.lastSeen, k.LaunchID
			}
		}
	}
	r, ok := b.rings[key]
	if !ok {
		return Result{LaunchID: key.LaunchID}, false
	}
	lines := r.lines
	dropped := r.dropped
	if limit > 0 && len(lines) > limit {
		dropped += len(lines) - limit
		lines = lines[len(lines)-limit:]
	}
	return Result{LaunchID: key.LaunchID, Lines: append([]Line{}, lines...), Dropped: dropped, Ended: !r.ended.IsZero()}, true
}

func (b *Book) sweepLocked(now time.Time) {
	for k, r := range b.rings {
		if !r.ended.IsZero() && now.Sub(r.ended) > Retention {
			delete(b.rings, k)
		}
	}
}

// minSecretLength is the shortest injected value removed by value: shorter ones ("1", "true")
// are settings, not secrets, and removing them would garble every line.
const minSecretLength = 8

// RemoveValues replaces every occurrence of values in text with a placeholder.
func RemoveValues(text string, values []string) string {
	for _, v := range values {
		if strings.Contains(text, v) {
			text = strings.ReplaceAll(text, v, "<secret>")
		}
	}
	return text
}

// SecretValues are the values of a launch's environment the node removes from its lines: every
// value but the runtime settings that hold no secret.
func SecretValues(env []string) []string {
	var out []string
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || len(value) < minSecretLength || notSecret[name] {
			continue
		}
		out = append(out, value)
	}
	return out
}

// SecretEnvValues are the values of env's variables whose name says secret (a token, key,
// password, credential): the ones a tool run with the node's own environment, such as uv, may
// print. Unlike SecretValues it keeps every other value, since the node's environment holds paths
// and settings its output names. Longest first, so a value containing another is removed whole.
func SecretEnvValues(env []string) []string {
	var out []string
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || len(value) < minSecretLength || !secretEnvName.MatchString(name) {
			continue
		}
		out = append(out, value)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

var secretEnvName = regexp.MustCompile(`(?i)key|token|secret|password|passwd|pwd|credential|auth|cookie|signature`)

// Placeholders for a launch's own ids in its lines. They name the chat and the agent rather than
// hide a secret, and Studio's reports use the same placeholder for the chat's id.
const (
	ChatIDPlaceholder  = "<chat-id>"
	AgentIDPlaceholder = "<agent-id>"
)

// nameIDs replaces the launch's own guild and agent ids with their placeholders, before the
// scrubber would take a long id for a token. The longer goes first, since an agent id may contain
// the guild's. An id is replaced only where it stands alone, not inside a longer word, and only
// when it is as long as a secret value: a shorter one is neither scrubbed nor removed, and naming
// it would garble ordinary words.
func nameIDs(text string, key Key) string {
	ids := [][2]string{{key.GuildID, ChatIDPlaceholder}, {key.AgentID, AgentIDPlaceholder}}
	if len(ids[1][0]) > len(ids[0][0]) {
		ids[0], ids[1] = ids[1], ids[0]
	}
	for _, id := range ids {
		text = replaceWord(text, id[0], id[1])
	}
	return text
}

// replaceWord replaces value in text where it isn't part of a longer token.
func replaceWord(text, value, with string) string {
	if len(value) < minSecretLength || !strings.Contains(text, value) {
		return text
	}
	var out strings.Builder
	last := 0
	for pos := 0; pos <= len(text)-len(value); {
		i := strings.Index(text[pos:], value)
		if i < 0 {
			break
		}
		start, end := pos+i, pos+i+len(value)
		if (start == 0 || !tokenBoundary(text[start-1])) && (end == len(text) || !tokenBoundary(text[end])) {
			out.WriteString(text[last:start])
			out.WriteString(with)
			last = end
			pos = end
			continue
		}
		pos = start + 1
	}
	out.WriteString(text[last:])
	return out.String()
}

var notSecret = map[string]bool{
	"PATH": true, "HOME": true, "PYTHONPATH": true, "PYTHONUNBUFFERED": true, "VIRTUAL_ENV": true,
	"UV_CACHE_DIR": true, "UV_PYTHON_INSTALL_DIR": true, "TMPDIR": true, "LANG": true, "LC_ALL": true,
	"FORGE_LAUNCH_ID": true, "FORGE_LAUNCH_MANIFEST": true, "FORGE_LAUNCH_RESULT": true,
}
