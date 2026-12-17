package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"
)

// A node restart leaves no orphans (agent-state-authority.md, "A node restart leaves no orphans").
// Each supervisor records, beside a launch's manifest, the process it started: its PID, process
// group and start time, and the launch it runs. At start, before its first record, a node kills
// every recorded group still proven the launch's, and every recorded process that is still the
// one it started, then removes the files. A reused PID is never killed: its start time differs.

// processRecordSuffix names a launch's process record, beside its manifest.
const processRecordSuffix = ".proc"

// Docker labels naming the node and launch a container runs for.
const (
	DockerLabelNode   = "ai.forge.node"
	DockerLabelLaunch = "ai.forge.launch"
)

// processRecord is what the sweep needs to find a launch's processes again.
type processRecord struct {
	PID        int    `json:"pid"`
	PGID       int    `json:"pgid,omitempty"`
	StartTime  int64  `json:"start_time"` // as processStartTime reports it
	LaunchID   string `json:"launch_id"`
	Generation int64  `json:"generation,omitempty"`
	GuildID    string `json:"guild_id"`
	AgentID    string `json:"agent_id"`
}

// recordAgentProcess records the process an agent's launch runs, beside its manifest.
func recordAgentProcess(agent *ManagedAgent, guildID string) {
	recordProcess(agent.LaunchFile, processRecord{
		PID: agent.GetPID(), PGID: agent.GetProcessGroupID(), LaunchID: agent.GetLaunchID(),
		Generation: agent.GetGeneration(), GuildID: guildID, AgentID: agent.ID,
	})
}

// recordProcess writes a launch's process record beside its manifest. It runs before Launch
// returns; a launch without a manifest records nothing.
func recordProcess(launchFile string, rec processRecord) {
	if launchFile == "" || rec.PID <= 0 {
		return
	}
	if start, err := processStartTime(rec.PID); err == nil {
		rec.StartTime = start
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	path := launchFile + processRecordSuffix
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		slog.Warn("failed to record a launch's process", "path", path, "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		slog.Warn("failed to record a launch's process", "path", path, "error", err)
	}
}

// SweepOrphans kills what an earlier run of this node left running and removes its launch files.
// A node calls it at start, before it writes its first record and launches anything.
func SweepOrphans(ctx context.Context, dataDir, nodeID string) error {
	dir := newLaunchFiles(dataDir, nodeID, "").nodeDir()
	var records []processRecord
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, processRecordSuffix) {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		var rec processRecord
		if json.Unmarshal(data, &rec) == nil && rec.PID > 0 {
			records = append(records, rec)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, rec := range records {
		if killOrphan(ctx, rec) {
			slog.Info("Stopped an agent an earlier run of this node left running",
				"guild", rec.GuildID, "agent", rec.AgentID, "launch_id", rec.LaunchID)
		}
	}
	return SweepLaunchFiles(dataDir, nodeID)
}

// killOrphan kills what the record names while it is still the launch's: the whole recorded group
// once it is proven the launch's, so a child that outlived its launcher (uvx) goes too; otherwise
// the recorded process if it still has the recorded start time. It reports whether it killed.
func killOrphan(ctx context.Context, rec processRecord) bool {
	if rec.PGID > 0 && groupIsTheLaunchs(ctx, rec) {
		if err := killProcessGroup(rec.PGID); err != nil {
			slog.Warn("failed to kill an orphaned agent's process group", "pgid", rec.PGID, "error", err)
			return false
		}
		waitGroupGone(ctx, rec.PGID, orphanKillWait)
		return true
	}
	if start, err := processStartTime(rec.PID); err != nil || rec.StartTime == 0 || start != rec.StartTime {
		return false
	}
	p, err := gopsprocess.NewProcessWithContext(ctx, int32(rec.PID))
	if err != nil {
		return false
	}
	if err := p.KillWithContext(ctx); err != nil {
		slog.Warn("failed to kill an orphaned agent process", "pid", rec.PID, "error", err)
		return false
	}
	waitGone(ctx, p, orphanKillWait)
	return true
}

// orphanKillWait bounds how long the sweep waits for a killed orphan to go.
const orphanKillWait = 3 * time.Second

// groupIsTheLaunchs reports whether the recorded process group is still the one the launch
// started. Its id is the launcher's PID, which the OS doesn't reuse while any member of the group
// lives: so the group is the launch's when its leader is alive with the recorded start time, or
// when the leader is gone and members remain. A leader alive with another start time is a reused
// PID leading a new group.
func groupIsTheLaunchs(_ context.Context, rec processRecord) bool {
	if rec.PGID != rec.PID || rec.StartTime == 0 {
		return false
	}
	start, err := processStartTime(rec.PGID)
	if err != nil {
		return true // the leader is gone; members left in its group are the launch's
	}
	return start == rec.StartTime
}

// waitGone waits, up to bound, for a killed process to be gone or a zombie.
func waitGone(ctx context.Context, p *gopsprocess.Process, bound time.Duration) {
	for deadline := time.Now().Add(bound); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		running, err := p.IsRunningWithContext(ctx)
		if err != nil || !running {
			return
		}
		if status, err := p.StatusWithContext(ctx); err == nil && len(status) > 0 && status[0] == gopsprocess.Zombie {
			return
		}
	}
}

// waitGroupGone waits, up to bound, for a killed process group to be gone.
func waitGroupGone(_ context.Context, pgid int, bound time.Duration) {
	for deadline := time.Now().Add(bound); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !processGroupExists(pgid) {
			return
		}
	}
}

// SweepDockerOrphans removes the containers labelled with this node's id: an earlier run's
// launches. It does nothing where Docker isn't reachable.
func SweepDockerOrphans(ctx context.Context, nodeID string) error {
	if strings.TrimSpace(nodeID) == "" {
		return nil
	}
	return sweepDockerContainers(ctx, nodeID)
}

func orphanError(what string, err error) error { return fmt.Errorf("%s: %w", what, err) }
