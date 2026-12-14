package agentlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/logstore"
)

// Shipper writes a node's buffered lines to the log store (launch-verdicts-and-agent-status.md,
// "Logs for one agent"): a new segment of each launch every SegmentEvery while it has new lines,
// and one at its end. A launch keeps at most MaxBytes; past that its oldest segments are deleted.
type Shipper struct {
	Book   *Book
	Store  *logstore.Store
	NodeID string
	// Every and MaxBytes default to logstore.SegmentEvery and logstore.MaxLaunchBytes.
	Every    time.Duration
	MaxBytes int64

	mu       sync.Mutex
	launches map[Key]*shippedLaunch
}

// shippedLaunch is what the shipper knows of a launch's segments in the store.
type shippedLaunch struct {
	prefix   string
	segments []logstore.Object // oldest first
	total    int64
	lastSeq  int64
}

// Run writes every Every, and at once when a launch ends, until ctx ends; then it writes what is
// left.
func (s *Shipper) Run(ctx context.Context) {
	every := s.Every
	if every <= 0 {
		every = logstore.SegmentEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.Flush(final)
			cancel()
			return
		case <-ticker.C:
		case <-s.Book.Ended():
		}
		s.Flush(ctx)
	}
}

// Flush writes every launch's new lines now. A batch that couldn't be written is kept for the
// next flush.
func (s *Shipper) Flush(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.launches == nil {
		s.launches = map[Key]*shippedLaunch{}
	}
	for _, batch := range s.Book.Take() {
		if err := s.write(ctx, batch); err != nil {
			slog.Warn("Could not write a launch's lines to the log store", "guild_id", batch.Key.GuildID,
				"agent_id", batch.Key.AgentID, "launch_id", batch.Key.LaunchID, "error", err)
			if ctx.Err() == nil && !errors.Is(err, logstore.ErrInvalidName) {
				s.Book.Return(batch)
			}
			continue
		}
		if batch.Ended {
			delete(s.launches, batch.Key)
		}
	}
}

func (s *Shipper) write(ctx context.Context, batch Batch) error {
	if len(batch.Lines) == 0 && batch.Lost == 0 {
		return nil
	}
	launch, err := s.launch(ctx, batch)
	if err != nil {
		return err
	}
	lines := make([]logstore.Line, 0, len(batch.Lines)+1)
	at := time.Now().UTC()
	if len(batch.Lines) > 0 {
		at = batch.Lines[0].At
	}
	if batch.Lost > 0 {
		lines = append(lines, logstore.Line{At: at, Source: SourceForge, NodeID: s.NodeID,
			Text: fmt.Sprintf("%d lines were not kept: the agent wrote them faster than they could be stored", batch.Lost)})
	}
	for _, l := range batch.Lines {
		lines = append(lines, logstore.Line{At: l.At, Source: l.Source, Text: l.Text, NodeID: s.NodeID})
	}
	seq := at.UnixNano()
	if seq <= launch.lastSeq {
		seq = launch.lastSeq + 1
	}
	key := launch.prefix + logstore.SegmentName(seq)
	size, err := s.Store.WriteSegment(ctx, key, lines)
	if err != nil {
		return err
	}
	launch.lastSeq = seq
	launch.segments = append(launch.segments, logstore.Object{Key: key, Size: size})
	launch.total += size
	limit := s.MaxBytes
	if limit <= 0 {
		limit = logstore.MaxLaunchBytes
	}
	for launch.total > limit && len(launch.segments) > 1 {
		oldest := launch.segments[0]
		if err := s.Store.Delete(ctx, oldest.Key); err != nil {
			slog.Warn("Could not delete a launch's oldest segment", "key", oldest.Key, "error", err)
			break
		}
		launch.segments = launch.segments[1:]
		launch.total -= oldest.Size
	}
	return nil
}

// launch is the shipper's state of a launch; the first time, it reads the segments already stored,
// which an earlier attempt on another node may have written.
func (s *Shipper) launch(ctx context.Context, batch Batch) (*shippedLaunch, error) {
	if launch, ok := s.launches[batch.Key]; ok {
		return launch, nil
	}
	prefix, err := logstore.LaunchPrefix(batch.OrgID, batch.Key.GuildID, batch.Key.AgentID, batch.Key.LaunchID)
	if err != nil {
		return nil, err
	}
	existing, err := s.Store.Segments(ctx, prefix)
	if err != nil {
		return nil, err
	}
	launch := &shippedLaunch{prefix: prefix, segments: existing}
	for _, obj := range existing {
		launch.total += obj.Size
		if seq, ok := logstore.SegmentSeq(obj.Key); ok && seq > launch.lastSeq {
			launch.lastSeq = seq
		}
	}
	s.launches[batch.Key] = launch
	return launch, nil
}
