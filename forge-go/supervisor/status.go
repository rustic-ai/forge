package supervisor

import (
	"time"

	"github.com/rustic-ai/forge/forge-go/launchevents"
)

// AgentStatusJSON defines the JSON payload written to the status store.
type AgentStatusJSON struct {
	State     string     `json:"state"`
	NodeID    string     `json:"node_id,omitempty"`
	PID       int        `json:"pid,omitempty"`
	Timestamp time.Time  `json:"timestamp"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// LaunchID is the launch this status belongs to; a status of another launch is stale.
	LaunchID string `json:"launch_id,omitempty"`
	// Attempt is the scheduler's placement attempt of the launch the status was written for
	// (SpawnRequest.Attempt); 0 when unknown. With LaunchID it tells an earlier attempt's
	// status from the current one's without comparing clocks.
	Attempt int `json:"attempt,omitempty"`
	// Reason and Terminal describe a failed launch (State "failed"), with core's reason codes.
	Reason   string `json:"reason,omitempty"`
	Terminal bool   `json:"terminal,omitempty"`
	Message  string `json:"message,omitempty"`
	// MissingCredentials names the credentials a credential_missing failure could not find.
	MissingCredentials []launchevents.CredentialNeed `json:"missing_credentials,omitempty"`
}
