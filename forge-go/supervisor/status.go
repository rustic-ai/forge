package supervisor

import (
	"time"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// AgentStatusJSON defines the JSON payload written to the status store.
type AgentStatusJSON struct {
	State     string    `json:"state"`
	NodeID    string    `json:"node_id,omitempty"`
	PID       int       `json:"pid,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	// LaunchID is the launch this status belongs to; a status of another launch is stale.
	LaunchID string `json:"launch_id,omitempty"`
	// Attempt is the scheduler's placement attempt of the launch the status was written for
	// (SpawnRequest.Attempt); 0 when unknown. With LaunchID it tells an earlier attempt's
	// status from the current one's without comparing clocks.
	Attempt int `json:"attempt,omitempty"`
	// Generation orders the placements of an agent (agent-state-authority.md, "One generation per
	// launch"): a status of a higher generation always wins the key, whatever the clocks say.
	Generation int64 `json:"generation,omitempty"`
	// Reason and Terminal describe a failed launch (State "failed"), with core's reason codes.
	Reason   string `json:"reason,omitempty"`
	Terminal bool   `json:"terminal,omitempty"`
	Message  string `json:"message,omitempty"`
	// Cause says what went wrong, when the node classified the failure; Terminal is then its
	// verdict. Fingerprint identifies the failure for the repeated-failure rule
	// (launchevents.Fingerprint); a node that doesn't classify writes neither.
	Cause       string `json:"cause,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	// MissingCredentials names the credentials a credential_missing failure could not find.
	MissingCredentials []launchevents.CredentialNeed `json:"missing_credentials,omitempty"`
}

// StatusWriteAllowed is the guard every status write passes (agent-state-authority.md, "Guarded
// status"): the write goes ahead when no status is stored, or the stored one is of a lower
// generation, or of the same generation unless it would replace a failed status with a status
// that is not failed.
func StatusWriteAllowed(stored, next *AgentStatusJSON) bool {
	if stored == nil {
		return true
	}
	if next.Generation != stored.Generation {
		return next.Generation > stored.Generation
	}
	return stored.State != "failed" || next.State == "failed"
}

// StatusOfLaunch reports whether a stored status belongs to that launch and generation, the only
// status a guarded delete removes.
func StatusOfLaunch(stored *AgentStatusJSON, launchID string, generation int64) bool {
	return stored != nil && stored.LaunchID == launchID && stored.Generation == generation
}
