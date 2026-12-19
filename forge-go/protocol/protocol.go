package protocol

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rustic-ai/forge/forge-go/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

type JSONB map[string]interface{}

// ControlPusher is a minimal interface for enqueueing control messages.
// Defined here (not in control/) to avoid import cycles: control imports protocol.
type ControlPusher interface {
	Push(ctx context.Context, queueKey string, payload []byte) error
}

type SpawnRequest struct {
	RequestID          string                 `json:"request_id"`
	OrganizationID     string                 `json:"organization_id,omitempty"`
	GuildID            string                 `json:"guild_id"`
	AgentSpec          AgentSpec              `json:"agent_spec"`
	DependencyProfiles []string               `json:"dependency_profiles,omitempty"`
	MessagingConfig    *MessagingConfig       `json:"messaging_config,omitempty"`
	MachineID          int                    `json:"machine_id,omitempty"`
	ClientType         string                 `json:"client_type,omitempty"`
	ClientProperties   JSONB                  `json:"client_properties,omitempty"`
	Requirements       CredentialRequirements `json:"credential_requirements,omitempty"`
	// SignInUser is the person whose own sign-ins the launch uses for the
	// providers PersonalSignIns lists (profile-schema.md, "Per-person
	// sign-ins"): the guild's owner. Forge sets both when it accepts the
	// spawn; a caller's values are replaced.
	SignInUser      string   `json:"sign_in_user,omitempty"`
	PersonalSignIns []string `json:"personal_sign_ins,omitempty"`
	// OAuthProviders are the providers the launch's OAuth needs name, as
	// Forge resolved them for the guild's organization when it accepted the
	// spawn (oauth-providers.md §4, "Agent nodes get the provider in the spawn
	// request"). A node reads them, never its own provider file or Forge's
	// provider table. A caller's values are replaced.
	OAuthProviders []SpawnOAuthProvider `json:"oauth_providers,omitempty"`
	ResponseMode   string               `json:"response_mode,omitempty"`
	TraceContext   map[string]string    `json:"trace_context,omitempty"`
	// LaunchID identifies this launch of the agent in every launch event, status and heartbeat
	// it produces (rusticai-core's launch protocol). The intake mints one when it is empty.
	LaunchID string `json:"launch_id,omitempty"`
	// Attempt counts the scheduler's placements of this launch; it resets with a new LaunchID.
	Attempt int `json:"attempt,omitempty"`
	// Generation orders the placements of the agent: minted by Forge for a new launch and for
	// every re-placement, kept by a resend. Nodes dedupe spawns by (LaunchID, Generation), and a
	// status of a higher generation always wins (agent-state-authority.md).
	Generation int64 `json:"generation,omitempty"`
}

// SpawnOAuthProvider is what a node needs to know of an OAuth provider a
// launch signs in with: whose sign-in it is, where its tokens refresh, and the
// provider revision a token must carry to be used.
type SpawnOAuthProvider struct {
	ID string `json:"id"`
	// SignIn is "organization" or "person".
	SignIn string `json:"sign_in"`
	// DisplayName names the provider in a refusal.
	DisplayName string `json:"display_name,omitempty"`
	// Revision is the provider revision a token must carry. A provider
	// Forge couldn't resolve carries -1, which no token has.
	Revision int64 `json:"revision,omitempty"`
}

const (
	SpawnResponseModeStarted = "started"
	SpawnResponseModeNone    = "none"
)

type StopRequest struct {
	RequestID      string `json:"request_id"`
	OrganizationID string `json:"organization_id,omitempty"`
	GuildID        string `json:"guild_id"`
	AgentID        string `json:"agent_id"`
	// LaunchID and Generation scope the stop: it stops a launch of that generation or lower, never
	// a higher one. Empty means the agent's current launch (agent-state-authority.md, "Stops name
	// their launch").
	LaunchID   string `json:"launch_id,omitempty"`
	Generation int64  `json:"generation,omitempty"`
}

const (
	PrepareRuntimePython           = "python_runtime"
	PrepareRuntimeAgentEnvironment = "agent_environment"
	RuntimePreparationV1Capability = "runtime_preparation_v1"
	// LaunchCausesCapability: the node classifies launch failures, with a cause and a fingerprint
	// on each failed status and record entry; the repeated-failure rule applies to its failures.
	LaunchCausesCapability = "launch_causes"
	// LogStoreCapability: the node writes its launches' lines and its preparation units' outcomes
	// to the log store its record names (NodeRecord.LogStore).
	LogStoreCapability = "log_store"
)

// PrepareRuntimeRequest asks a worker to populate its local UV cache without
// starting an agent process.
type PrepareRuntimeRequest struct {
	RequestID      string    `json:"request_id"`
	OrganizationID string    `json:"organization_id,omitempty"`
	GuildID        string    `json:"guild_id"`
	Kind           string    `json:"kind"`
	AgentSpec      AgentSpec `json:"agent_spec,omitempty"`
	// PreparationID and Unit name the file the node writes the attempt's outcome and output to in
	// the log store: preparations/{preparation_id}/{node_id}/{unit}.log. A node without a store,
	// or a request without them, writes none.
	PreparationID string `json:"preparation_id,omitempty"`
	Unit          string `json:"unit,omitempty"`
}

type PrepareRuntimeResponse struct {
	RequestID string `json:"request_id"`
	Success   bool   `json:"success"`
	NodeID    string `json:"node_id,omitempty"`
	Cached    bool   `json:"cached,omitempty"`
	// Error is the failure's text, as nodes sent it before Failure, so an older server still logs
	// it. Failure is the failure, classified; both are set when Success is false.
	Error   string          `json:"error,omitempty"`
	Failure *PrepareFailure `json:"failure,omitempty"`
}

// PrepareFailure is a failed preparation, classified as a launch failure is
// (launch-preparation-failures.md, "From the node"): its reason and cause, whether retrying can
// help, the message naming the problem, and the tail of the tool's output, scrubbed.
type PrepareFailure struct {
	Reason   string   `json:"reason"`
	Cause    string   `json:"cause,omitempty"`
	Terminal bool     `json:"terminal"`
	Message  string   `json:"message"`
	Lines    []string `json:"lines,omitempty"`
}

// Limits of a preparation failure's lines: the newest are kept.
const (
	MaxPrepareLines     = 200
	MaxPrepareLineBytes = 64 * 1024
)

// CapLines keeps the newest lines within maxLines and maxBytes, dropping the oldest first.
func CapLines(lines []string, maxLines, maxBytes int) []string {
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	total := 0
	start := len(lines)
	for start > 0 && total+len(lines[start-1]) <= maxBytes {
		total += len(lines[start-1])
		start--
	}
	return append([]string(nil), lines[start:]...)
}

type SpawnResponse struct {
	RequestID string `json:"request_id"`
	Success   bool   `json:"success"`
	Message   string `json:"message,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	PID       int    `json:"pid,omitempty"`
	// LaunchID names the launch the agent runs under when it differs from the request's: a spawn
	// refused because the agent's launch is still live is answered with that launch, which the
	// caller adopts (agent-state-authority.md, "A newer launch never replaces a live older one").
	LaunchID string `json:"launch_id,omitempty"`
}

// CommandStamp travels beside the payload of every command the leader sends a node, never inside
// it, so a resend is stamped from the latest record (agent-state-authority.md, "The token fences
// every write and command" and "A spawn sent before a fence or restart never starts").
type CommandStamp struct {
	// Token is the leader lease token the command was sent under; a node refuses a command with a
	// lower token than the highest it has seen.
	Token int64 `json:"token,omitempty"`
	// NodeIncarnation and NodeEpoch come from the node's record the leader last read. A node takes
	// a spawn or prepare command only when both are its own and it holds its lease.
	NodeIncarnation string `json:"node_incarnation,omitempty"`
	NodeEpoch       int64  `json:"node_epoch,omitempty"`
}

type StopResponse struct {
	RequestID string `json:"request_id"`
	Success   bool   `json:"success"`
	Message   string `json:"message,omitempty"`
}

type ErrorResponse struct {
	RequestID string `json:"request_id"`
	Success   bool   `json:"success"`
	Error     string `json:"error"`
	// Reason and Cause type a refusal with the launch failure it published
	// (spawn_rejected and consent_required for an effect not agreed), so a
	// client raises a typed error. Untyped errors leave them out.
	Reason string `json:"reason,omitempty"`
	Cause  string `json:"cause,omitempty"`
}

// PushSpawnRequest serialises req and enqueues it via the given ControlPusher.
func PushSpawnRequest(ctx context.Context, pusher ControlPusher, req SpawnRequest) error {
	ctx, span := otel.Tracer("forge.control").Start(ctx, "queue.publish")
	defer span.End()

	if req.TraceContext == nil {
		req.TraceContext = make(map[string]string)
	}
	propagator := otel.GetTextMapPropagator()
	propagator.Inject(ctx, propagation.MapCarrier(req.TraceContext))

	wrapper := map[string]interface{}{
		"command": "spawn",
		"payload": req,
	}

	data, err := json.Marshal(wrapper)
	if err != nil {
		return fmt.Errorf("serialize spawn request wrapper: %w", err)
	}

	const queueName = "forge:control:requests"

	if err := pusher.Push(ctx, queueName, data); err != nil {
		telemetry.AddQueueProcessingError(queueName, "spawn", "push_failed")
		return fmt.Errorf("push to %s: %w", queueName, err)
	}

	telemetry.AddQueuePublish(queueName, "spawn")

	return nil
}

// PushStopRequest routes an owned workload stop through Forge's existing
// control plane and supervisor path.
func PushStopRequest(ctx context.Context, pusher ControlPusher, req StopRequest) error {
	wrapper := map[string]interface{}{"command": "stop", "payload": req}
	data, err := json.Marshal(wrapper)
	if err != nil {
		return fmt.Errorf("serialize stop request wrapper: %w", err)
	}
	const queueName = "forge:control:requests"
	if err := pusher.Push(ctx, queueName, data); err != nil {
		telemetry.AddQueueProcessingError(queueName, "stop", "push_failed")
		return fmt.Errorf("push to %s: %w", queueName, err)
	}
	telemetry.AddQueuePublish(queueName, "stop")
	return nil
}
