// Package agentlog buffers a node's lines for each launch it runs until they are written to the
// shared log store (launch-verdicts-and-agent-status.md, "Logs for one agent"): the agent's output
// and the node's own lines about the launch, scrubbed of secrets before they are kept.
package agentlog

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/forgepath"
)

const (
	// Capacity is how many unwritten lines a launch's buffer keeps: the newest.
	Capacity = 2000
	// Retention is how long an ended launch's buffer is kept when nothing writes it.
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
	lines    []Line // unwritten, oldest first, at most Capacity
	lost     int    // unwritten lines pushed out of the buffer
	secrets  []string
	orgID    string
	ended    time.Time
	lastSeen time.Time
}

// Book holds every launch's buffer on a node.
type Book struct {
	mu      sync.Mutex
	rings   map[Key]*ring
	now     func() time.Time
	changed chan struct{}
}

// NewBook returns an empty book.
func NewBook() *Book {
	return &Book{rings: map[Key]*ring{}, now: time.Now, changed: make(chan struct{}, 1)}
}

// Default is the node's book: its supervisors and its control handler write to it, and its
// shipper writes it to the log store.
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
		// Lines have the launch's ids and the node's folders named before its secrets are removed,
		// so a value is matched in the same form; a value that is only an id, or a path in the
		// Forge home, is not a secret.
		v = NameFolders(nameIDs(v, key))
		if len(v) >= minSecretLength && !notSecretValue(v) {
			kept = append(kept, v)
		}
	}
	// Longest first, so a value containing another is removed whole.
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ringLocked(key).secrets = kept
}

// SetOrganization records the organization whose chat runs the launch: its lines are written
// under it. A launch's lines are held until it is known.
func (b *Book) SetOrganization(key Key, orgID string) {
	if key.LaunchID == "" || key.GuildID == "" || key.AgentID == "" || orgID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ringLocked(key).orgID = orgID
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
	line := Line{At: now.UTC(), Source: source, Text: Scrub(RemoveValues(NameFolders(nameIDs(text, key)), r.secrets))}
	r.lines = append(r.lines, line)
	if over := len(r.lines) - Capacity; over > 0 {
		r.lines = append([]Line(nil), r.lines[over:]...)
		r.lost += over
	}
	r.lastSeen = now
}

// AppendText keeps each line of a multi-line text, such as a tool's output.
func (b *Book) AppendText(key Key, source, text string) {
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		b.Append(key, source, strings.TrimRight(line, "\r"))
	}
}

// End marks a launch ended: its last lines are written at once. Ending a launch twice keeps the
// first end.
func (b *Book) End(key Key) {
	b.mu.Lock()
	if r, ok := b.rings[key]; ok && r.ended.IsZero() {
		r.ended = b.now()
	}
	b.mu.Unlock()
	select {
	case b.changed <- struct{}{}:
	default:
	}
}

// Ended signals when a launch ends, so its last lines are written without waiting.
func (b *Book) Ended() <-chan struct{} { return b.changed }

// Writer returns a function that keeps lines of one launch from one source.
func (b *Book) Writer(key Key, source string) func(string) {
	return func(text string) { b.Append(key, source, text) }
}

// Peek returns a launch's unwritten lines, oldest first.
func (b *Book) Peek(key Key) []Line {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r, ok := b.rings[key]; ok {
		return append([]Line{}, r.lines...)
	}
	return nil
}

// Batch is a launch's lines taken to be written.
type Batch struct {
	Key   Key
	OrgID string
	Lines []Line
	// Lost counts unwritten lines the buffer dropped before they could be written.
	Lost int
	// Ended is set when the launch has ended: this is its last batch.
	Ended bool
}

// Take takes every launch's unwritten lines whose organization is known. An ended launch's buffer
// goes with its last batch. A batch that couldn't be written is given back with Return.
func (b *Book) Take() []Batch {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweepLocked(b.now())
	var out []Batch
	for key, r := range b.rings {
		ended := !r.ended.IsZero()
		if r.orgID == "" || (len(r.lines) == 0 && r.lost == 0 && !ended) {
			continue
		}
		out = append(out, Batch{Key: key, OrgID: r.orgID, Lines: r.lines, Lost: r.lost, Ended: ended})
		r.lines, r.lost = nil, 0
		if ended {
			delete(b.rings, key)
		}
	}
	return out
}

// Return gives back a batch that couldn't be written, ahead of the lines kept since.
func (b *Book) Return(batch Batch) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.ringLocked(batch.Key)
	if r.orgID == "" {
		r.orgID = batch.OrgID
	}
	if batch.Ended && r.ended.IsZero() {
		r.ended = b.now()
	}
	r.lines = append(append([]Line(nil), batch.Lines...), r.lines...)
	r.lost += batch.Lost
	if over := len(r.lines) - Capacity; over > 0 {
		r.lines = append([]Line(nil), r.lines[over:]...)
		r.lost += over
	}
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

// Placeholders for the node's own folders in its lines: its Forge home, and the folder of an
// environment under it.
const (
	ForgeHomePlaceholder = "<forge-home>"
	EnvPlaceholder       = "<env>"
)

// notSecretValue is a value, named, that is no secret: only a launch's id, or a path in the
// node's Forge home.
func notSecretValue(v string) bool {
	return v == ChatIDPlaceholder || v == AgentIDPlaceholder || v == EnvPlaceholder ||
		strings.HasPrefix(v, ForgeHomePlaceholder)
}

// envFolderPattern is an environment's folder under the Forge home: envs/<32 hex>, or
// envs/platform-<32 hex> for the platform-only one (lockedenv.Dir, lockedenv.PlatformDir).
var envFolderPattern = regexp.MustCompile(`\benvs([/\\])(?:platform-)?[0-9a-f]{32}\b`)

// NameFolders replaces the node's Forge home with <forge-home> and an environment's folder name
// with <env>, before the scrubber would take an environment's key for a secret. Naming the Forge
// home also keeps the user's name and home folder out of the line.
func NameFolders(text string) string {
	if home := forgepath.ForgeHome(); home != "" && filepath.Dir(home) != home {
		text = replacePath(text, home, ForgeHomePlaceholder)
	}
	return envFolderPattern.ReplaceAllString(text, "envs${1}"+EnvPlaceholder)
}

// ScrubOnNode is Scrub for the node's own text about a launch, such as a tool's output: its
// folders are named first.
func ScrubOnNode(text string) string { return Scrub(NameFolders(text)) }

// replacePath replaces a folder's path in text where it is the whole path or its start, not part
// of a longer name or path.
func replacePath(text, path, with string) string {
	if !strings.Contains(text, path) {
		return text
	}
	var out strings.Builder
	last := 0
	for pos := 0; pos <= len(text)-len(path); {
		i := strings.Index(text[pos:], path)
		if i < 0 {
			break
		}
		start, end := pos+i, pos+i+len(path)
		if (start == 0 || !pathNameChar(text[start-1])) && (end == len(text) || !nameChar(text[end])) {
			out.WriteString(text[last:start])
			out.WriteString(with)
			last, pos = end, end
			continue
		}
		pos = start + 1
	}
	out.WriteString(text[last:])
	return out.String()
}

func nameChar(c byte) bool { return c == '.' || (c != '/' && tokenBoundary(c)) }

func pathNameChar(c byte) bool { return nameChar(c) || c == '/' || c == '\\' }

// nameIDs replaces the launch's own guild and agent ids with their placeholders, before the
// scrubber would take a long id for a token. The longer goes first, since an agent id may contain
// the guild's. An id is replaced only where it stands alone, not inside a longer word ('/' bounds
// a word, so an id in a path is named, in lines and secret values alike), and only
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

// replaceWord replaces value in text where it isn't part of a longer token; '/' is a boundary.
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
		if (start == 0 || !idChar(text[start-1])) && (end == len(text) || !idChar(text[end])) {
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

// idChar is a character an id's word continues with: a token character other than '/'.
func idChar(c byte) bool { return c != '/' && tokenBoundary(c) }

var notSecret = map[string]bool{
	"PATH": true, "HOME": true, "PYTHONPATH": true, "PYTHONUNBUFFERED": true, "VIRTUAL_ENV": true,
	"UV_CACHE_DIR": true, "UV_PYTHON_INSTALL_DIR": true, "TMPDIR": true, "LANG": true, "LC_ALL": true,
	"FORGE_LAUNCH_ID": true, "FORGE_LAUNCH_MANIFEST": true, "FORGE_LAUNCH_RESULT": true,
}
