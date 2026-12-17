// Package logstore is the shared log store (launch-verdicts-and-agent-status.md, "Logs for one
// agent"): nodes write their launches' lines and their preparations' outcomes to it, and any
// server replica reads them from it. It is Forge's filesystem store, a folder, a shared mount or a
// bucket, named by FORGE_LOG_STORE on servers and nodes alike.
//
// Keys:
//
//	agents/{org_id}/{guild_id}/{agent_id}/{launch_id}/{seq}.log   a launch's segments
//	preparations/{preparation_id}/{node_id}/{unit}.log            a preparation unit's last attempt
//
// A segment holds one JSON line per log line. Its seq is the time of its first line in Unix
// nanoseconds, zero padded, so the segments of a launch sort by name in the order they were
// written, whichever node wrote them. A unit's file is plain text.
package logstore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"

	"github.com/rustic-ai/forge/forge-go/filesystem"
	"github.com/rustic-ai/forge/forge-go/forgepath"
)

const (
	// EnvLocation names the store: a file:// path or an s3:// URL.
	EnvLocation = "FORGE_LOG_STORE"
	// SegmentEvery is how often a node writes a launch's new lines.
	SegmentEvery = 5 * time.Second
	// MaxLaunchBytes is the most a launch keeps; its oldest segments go first.
	MaxLaunchBytes = 5 << 20
	// Retention is how long a launch's segments and a preparation's files are kept after it ends.
	Retention = 7 * 24 * time.Hour
	// SweepEvery is how often the leader removes what is past retention.
	SweepEvery = time.Hour

	agentsRoot       = "agents"
	preparationsRoot = "preparations"
	segmentSuffix    = ".log"
)

// ErrInvalidName is an id that can't name a key: empty, ".", "..", or holding a slash.
var ErrInvalidName = errors.New("logstore: invalid name")

// Line is one line of a launch's log.
type Line struct {
	At     time.Time `json:"at"`
	Source string    `json:"source"`
	Text   string    `json:"text"`
	NodeID string    `json:"node_id,omitempty"`
}

// Object is one stored object: its key under the store's prefix, its size and when it was
// written.
type Object struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Store is an open log store.
type Store struct {
	bucket   *blob.Bucket
	prefix   string
	location string
}

// ConfiguredLocation is the store FORGE_LOG_STORE names, else logs/ under the Forge home.
func ConfiguredLocation() string {
	if location := strings.TrimSpace(os.Getenv(EnvLocation)); location != "" {
		return location
	}
	return forgepath.Resolve("logs")
}

// Open opens the store at location.
func Open(ctx context.Context, location string) (*Store, error) {
	shown, err := filesystem.LocationWithoutCredentials(location)
	if err != nil {
		return nil, err
	}
	bucket, prefix, err := filesystem.OpenLocation(ctx, location)
	if err != nil {
		return nil, fmt.Errorf("open log store %s: %w", shown, err)
	}
	return &Store{bucket: bucket, prefix: prefix, location: shown}, nil
}

// New wraps an open bucket, for tests: location is what the store advertises.
func New(bucket *blob.Bucket, location string) *Store {
	return &Store{bucket: bucket, location: location}
}

// Location is the store's location without credentials, as nodes advertise it and servers
// compare it.
func (s *Store) Location() string { return s.location }

// Close closes the store's bucket.
func (s *Store) Close() error { return s.bucket.Close() }

// ValidName reports whether an id can be one part of a key.
func ValidName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 512 {
		return false
	}
	for _, c := range name {
		if c == '/' || c == '\\' || c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func join(parts ...string) (string, error) {
	for _, p := range parts {
		if !ValidName(p) {
			return "", fmt.Errorf("%w: %q", ErrInvalidName, p)
		}
	}
	return strings.Join(parts, "/"), nil
}

// AgentPrefix is where an agent's launches are, with a trailing slash.
func AgentPrefix(orgID, guildID, agentID string) (string, error) {
	p, err := join(orgID, guildID, agentID)
	if err != nil {
		return "", err
	}
	return agentsRoot + "/" + p + "/", nil
}

// LaunchPrefix is where a launch's segments are, with a trailing slash.
func LaunchPrefix(orgID, guildID, agentID, launchID string) (string, error) {
	p, err := join(orgID, guildID, agentID, launchID)
	if err != nil {
		return "", err
	}
	return agentsRoot + "/" + p + "/", nil
}

// SegmentName is a segment's name within its launch.
func SegmentName(seq int64) string { return fmt.Sprintf("%020d%s", seq, segmentSuffix) }

// PreparationKey is where a preparation unit's last attempt on a node is.
func PreparationKey(preparationID, nodeID, unit string) (string, error) {
	p, err := join(preparationID, nodeID, unit)
	if err != nil {
		return "", err
	}
	return preparationsRoot + "/" + p + segmentSuffix, nil
}

func (s *Store) full(key string) string {
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

func (s *Store) relative(key string) string {
	if s.prefix == "" {
		return key
	}
	return strings.TrimPrefix(key, s.prefix+"/")
}

// write writes one object whole.
func (s *Store) write(ctx context.Context, key string, data []byte, contentType string) error {
	return s.bucket.WriteAll(ctx, s.full(key), data, &blob.WriterOptions{ContentType: contentType})
}

// WriteSegment writes a launch segment and returns its size.
func (s *Store) WriteSegment(ctx context.Context, key string, lines []Line) (int64, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, line := range lines {
		if err := enc.Encode(line); err != nil {
			return 0, err
		}
	}
	if err := s.write(ctx, key, buf.Bytes(), "application/x-ndjson"); err != nil {
		return 0, err
	}
	return int64(buf.Len()), nil
}

// WriteText writes lines as a text object, replacing any earlier one.
func (s *Store) WriteText(ctx context.Context, key string, lines []string) error {
	text := strings.Join(lines, "\n")
	if text != "" {
		text += "\n"
	}
	return s.write(ctx, key, []byte(text), "text/plain; charset=utf-8")
}

// ReadText reads a text object's lines; found is false when there is none.
func (s *Store) ReadText(ctx context.Context, key string) (lines []string, found bool, err error) {
	data, err := s.bucket.ReadAll(ctx, s.full(key))
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	text := strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if text == "" {
		return []string{}, true, nil
	}
	return strings.Split(text, "\n"), true, nil
}

// Delete removes one object; a missing one is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	err := s.bucket.Delete(ctx, s.full(key))
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil
	}
	return err
}

// List lists every object under prefix, sorted by key.
func (s *Store) List(ctx context.Context, prefix string) ([]Object, error) {
	iter := s.bucket.List(&blob.ListOptions{Prefix: s.full(prefix)})
	var out []Object
	for {
		obj, err := iter.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if obj.IsDir {
			continue
		}
		out = append(out, Object{Key: s.relative(obj.Key), Size: obj.Size, ModTime: obj.ModTime})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// listDirs lists the names of the folders directly under prefix.
func (s *Store) listDirs(ctx context.Context, prefix string) ([]string, error) {
	iter := s.bucket.List(&blob.ListOptions{Prefix: s.full(prefix), Delimiter: "/"})
	var out []string
	for {
		obj, err := iter.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !obj.IsDir {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(s.relative(obj.Key), prefix), "/")
		if name != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Segments lists a launch's segments, oldest first.
func (s *Store) Segments(ctx context.Context, launchPrefix string) ([]Object, error) {
	objects, err := s.List(ctx, launchPrefix)
	if err != nil {
		return nil, err
	}
	out := objects[:0]
	for _, obj := range objects {
		name := strings.TrimPrefix(obj.Key, launchPrefix)
		if !strings.Contains(name, "/") && strings.HasSuffix(name, segmentSuffix) {
			out = append(out, obj)
		}
	}
	return out, nil
}

// LatestLaunch is an agent's newest launch with segments: launch ids sort by the time they were
// minted. It is "" when the agent has none.
func (s *Store) LatestLaunch(ctx context.Context, orgID, guildID, agentID string) (string, error) {
	prefix, err := AgentPrefix(orgID, guildID, agentID)
	if err != nil {
		return "", err
	}
	launches, err := s.listDirs(ctx, prefix)
	if err != nil {
		return "", err
	}
	for i := len(launches) - 1; i >= 0; i-- {
		segments, err := s.Segments(ctx, prefix+launches[i]+"/")
		if err != nil {
			return "", err
		}
		if len(segments) > 0 {
			return launches[i], nil
		}
	}
	return "", nil
}

// ReadLaunch reads up to limit of a launch's newest lines, oldest first, reading its newest
// segments only. dropped counts the older lines of the segments read that weren't returned, and
// more is set when older segments weren't read. found is false when the launch has no segments.
func (s *Store) ReadLaunch(ctx context.Context, orgID, guildID, agentID, launchID string, limit int) (lines []Line, dropped int, more, found bool, err error) {
	prefix, err := LaunchPrefix(orgID, guildID, agentID, launchID)
	if err != nil {
		return nil, 0, false, false, err
	}
	segments, err := s.Segments(ctx, prefix)
	if err != nil {
		return nil, 0, false, false, err
	}
	if len(segments) == 0 {
		return []Line{}, 0, false, false, nil
	}
	var chunks [][]Line
	count := 0
	i := len(segments) - 1
	for ; i >= 0 && (limit <= 0 || count < limit); i-- {
		chunk, err := s.readSegment(ctx, segments[i].Key)
		if gcerrors.Code(err) == gcerrors.NotFound {
			continue // removed by the node's cap since it was listed
		}
		if err != nil {
			return nil, 0, false, true, err
		}
		chunks = append(chunks, chunk)
		count += len(chunk)
	}
	lines = make([]Line, 0, count)
	for j := len(chunks) - 1; j >= 0; j-- {
		lines = append(lines, chunks[j]...)
	}
	sort.SliceStable(lines, func(a, b int) bool { return lines[a].At.Before(lines[b].At) })
	if limit > 0 && len(lines) > limit {
		dropped = len(lines) - limit
		lines = lines[dropped:]
	}
	return lines, dropped, i >= 0, true, nil
}

func (s *Store) readSegment(ctx context.Context, key string) ([]Line, error) {
	data, err := s.bucket.ReadAll(ctx, s.full(key))
	if err != nil {
		return nil, err
	}
	var out []Line
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		var line Line
		if json.Unmarshal(scanner.Bytes(), &line) == nil {
			out = append(out, line)
		}
	}
	return out, scanner.Err()
}

// LaunchRef names one launch in the store.
type LaunchRef struct {
	OrgID, GuildID, AgentID, LaunchID string
}

// Sweep removes every launch whose newest segment was written more than retention before now and
// that running doesn't report as still running, and every preparation whose newest file was. The
// keys carry the ids it needs; there is no index. It returns how many objects it removed.
func (s *Store) Sweep(ctx context.Context, now time.Time, retention time.Duration, running func(LaunchRef) bool) (int, error) {
	removed := 0
	cutoff := now.Add(-retention)
	type group struct {
		newest  time.Time
		objects []string
		launch  *LaunchRef
	}
	sweep := func(root string, depth int) error {
		objects, err := s.List(ctx, root+"/")
		if err != nil {
			return err
		}
		groups := map[string]*group{}
		var order []string
		for _, obj := range objects {
			parts := strings.Split(obj.Key, "/")
			if len(parts) < depth+2 {
				continue
			}
			name := path.Join(parts[:depth+1]...)
			g := groups[name]
			if g == nil {
				g = &group{}
				if root == agentsRoot {
					g.launch = &LaunchRef{OrgID: parts[1], GuildID: parts[2], AgentID: parts[3], LaunchID: parts[4]}
				}
				groups[name] = g
				order = append(order, name)
			}
			if obj.ModTime.After(g.newest) {
				g.newest = obj.ModTime
			}
			g.objects = append(g.objects, obj.Key)
		}
		for _, name := range order {
			g := groups[name]
			if !g.newest.Before(cutoff) {
				continue
			}
			if g.launch != nil && running != nil && running(*g.launch) {
				continue
			}
			for _, key := range g.objects {
				if err := s.Delete(ctx, key); err != nil {
					return err
				}
				removed++
			}
		}
		return nil
	}
	if err := sweep(agentsRoot, 4); err != nil {
		return removed, err
	}
	if err := sweep(preparationsRoot, 1); err != nil {
		return removed, err
	}
	return removed, nil
}

// SegmentSeq reads the seq of a segment's key, or false for another key.
func SegmentSeq(key string) (int64, bool) {
	name := path.Base(key)
	if !strings.HasSuffix(name, segmentSuffix) {
		return 0, false
	}
	seq, err := strconv.ParseInt(strings.TrimSuffix(name, segmentSuffix), 10, 64)
	return seq, err == nil
}
