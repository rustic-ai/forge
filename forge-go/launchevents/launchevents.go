// Package launchevents publishes rustic-ai core's typed launch protocol from Forge.
//
// A runtime reports what happened to one launch of one agent with an AgentLaunchEvent on the
// guild's agent_lifecycle_topic. The guild manager is the only member that records launch status;
// Forge reports facts and never translates them into status itself, except for the guild
// manager's own launch, which no manager can report.
//
// The types mirror rustic_ai.core.agents.system.launch and the health models in
// rustic_ai.core.guild.agent_ext.mixins.health. A contract test keeps them equal.
package launchevents

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

const (
	// Topic is GuildTopics.AGENT_LIFECYCLE_TOPIC.
	Topic = "agent_lifecycle_topic"
	// GuildStatusTopic is GuildTopics.GUILD_STATUS_TOPIC.
	GuildStatusTopic = "guild_status_topic"

	EventFormat        = "rustic_ai.core.agents.system.launch.AgentLaunchEvent"
	HealthReportFormat = "rustic_ai.core.guild.agent_ext.mixins.health.AgentsHealthReport"
	RetryFormat        = "rustic_ai.core.agents.system.launch.RetryAgentLaunchRequest"
	StopGuildFormat    = "rustic_ai.core.agents.system.models.StopGuildRequest"
	RemoveAgentFormat  = "rustic_ai.core.agents.system.models.RemoveAgentRequest"

	// Source names Forge as the reporter in an event's source field.
	Source = "forge"
)

// Platform senders: fixed agent tags of platform-originated protocol requests
// (rustic_ai.core.agents.system.launch.PlatformSenders). The user travels in the payload.
const (
	SenderGateway     = "gateway"
	SenderPlatformAPI = "platform_api"
	SenderPlatformCLI = "platform_cli"
)

// Reason is LaunchFailureReason.
type Reason string

const (
	ReasonLaunchConfigTooLarge   Reason = "launch_config_too_large"
	ReasonExecFailed             Reason = "exec_failed"
	ReasonAgentClassNotFound     Reason = "agent_class_not_found"
	ReasonCredentialMissing      Reason = "credential_missing"
	ReasonInvalidSpec            Reason = "invalid_spec"
	ReasonAgentImportFailed      Reason = "agent_import_failed"
	ReasonAgentInitFailed        Reason = "agent_init_failed"
	ReasonDependencyInstall      Reason = "dependency_install_failed"
	ReasonImageUnavailable       Reason = "image_unavailable"
	ReasonContainerCreateFailed  Reason = "container_create_failed"
	ReasonCrashLoop              Reason = "crash_loop"
	ReasonCrashed                Reason = "crashed"
	ReasonSandboxUnavailable     Reason = "sandbox_unavailable"
	ReasonNodeUnavailable        Reason = "node_unavailable"
	ReasonDispatchTimeout        Reason = "dispatch_timeout"
	ReasonLaunchTimeout          Reason = "launch_timeout"
	ReasonLaunchDeadlineExceeded Reason = "launch_deadline_exceeded"
	ReasonSpawnRejected          Reason = "spawn_rejected"
	ReasonInternalError          Reason = "internal_error"
	ReasonCredentialRejected     Reason = "credential_rejected"
	ReasonCredentialExpired      Reason = "credential_expired"
	// ReasonNodeLost: the node's lease expired, the launch was fenced, or the node restarted and
	// its orphan sweep stopped the launch (agent-state-authority.md, "Silence and observation").
	ReasonNodeLost Reason = "node_lost"
)

// AllReasons lists every reason, in core's order.
var AllReasons = []Reason{
	ReasonLaunchConfigTooLarge, ReasonExecFailed, ReasonAgentClassNotFound, ReasonCredentialMissing,
	ReasonInvalidSpec, ReasonAgentImportFailed, ReasonAgentInitFailed, ReasonDependencyInstall,
	ReasonImageUnavailable, ReasonContainerCreateFailed, ReasonCrashLoop, ReasonCrashed,
	ReasonSandboxUnavailable, ReasonNodeUnavailable, ReasonDispatchTimeout, ReasonLaunchTimeout,
	ReasonLaunchDeadlineExceeded, ReasonSpawnRejected, ReasonInternalError,
	ReasonCredentialRejected, ReasonCredentialExpired, ReasonNodeLost,
}

// silenceReasons is SILENCE_REASONS: failures inferred from the scheduler hearing nothing, which
// evidence of the launch can withdraw. Every other reason is an observation.
var silenceReasons = map[Reason]bool{
	ReasonDispatchTimeout: true,
	ReasonLaunchTimeout:   true,
	ReasonNodeLost:        true,
}

// SilenceReasons lists the silence reasons, in AllReasons order.
func SilenceReasons() []Reason {
	var out []Reason
	for _, r := range AllReasons {
		if silenceReasons[r] {
			out = append(out, r)
		}
	}
	return out
}

// IsSilence reports a failure inferred from silence rather than observed.
func IsSilence(reason Reason) bool { return silenceReasons[reason] }

// terminalReasons is TERMINAL_REASONS: failures no retry clears without someone acting.
var terminalReasons = map[Reason]bool{
	ReasonLaunchConfigTooLarge:   true,
	ReasonAgentClassNotFound:     true,
	ReasonCredentialMissing:      true,
	ReasonInvalidSpec:            true,
	ReasonAgentImportFailed:      true,
	ReasonCrashLoop:              true,
	ReasonCrashed:                true,
	ReasonLaunchDeadlineExceeded: true,
	ReasonSpawnRejected:          true,
	ReasonCredentialRejected:     true,
	ReasonCredentialExpired:      true,
}

// IsTerminal reports whether a failure for this reason ends the launch.
func IsTerminal(reason Reason) bool { return terminalReasons[reason] }

// IsKnown reports whether reason is one of core's reasons.
func IsKnown(reason Reason) bool {
	for _, r := range AllReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// Phase is AgentLaunchPhase.
type Phase string

const (
	PhaseRequested Phase = "requested"
	PhasePreparing Phase = "preparing"
	PhaseStarted   Phase = "started"
	PhaseReady     Phase = "ready"
	PhaseRetrying  Phase = "retrying"
	PhaseFailed    Phase = "failed"
	PhaseCrashed   Phase = "crashed"
	// PhaseRecovered: a launch failed from silence was found running; the failure is withdrawn.
	PhaseRecovered Phase = "recovered"
	// PhaseAdopted: the agent runs under another launch, which the scheduler adopted; Detail
	// names it (launch_id is the adopted launch, detail.replaced_launch_id the one it replaced).
	PhaseAdopted Phase = "adopted"
)

// CredentialNeed is CredentialNeed: one credential a launch could not find.
type CredentialNeed struct {
	Kind     string  `json:"kind"` // "secret" or "oauth"
	Key      *string `json:"key"`
	Provider *string `json:"provider"`
	Label    string  `json:"label"`
}

// Event is AgentLaunchEvent.
type Event struct {
	GuildID     string  `json:"guild_id"`
	AgentID     string  `json:"agent_id"`
	LaunchID    string  `json:"launch_id"`
	Phase       Phase   `json:"phase"`
	Reason      *Reason `json:"reason"`
	Cause       *Cause  `json:"cause,omitempty"`
	Terminal    bool    `json:"terminal"`
	Message     string  `json:"message"`
	Attempt     *int    `json:"attempt"`
	MaxAttempts *int    `json:"max_attempts"`
	NextRetryAt *string `json:"next_retry_at"`
	// RetryInS is how long until the retry, so a receiver times it by its own clock.
	RetryInS *float64 `json:"retry_in_s,omitempty"`
	// PreparingStage says what a preparing launch is doing: StagePackages or StageImage.
	PreparingStage *string        `json:"preparing_stage,omitempty"`
	Detail         map[string]any `json:"detail"`
	At             string         `json:"at"`
	Source         string         `json:"source"`

	MissingCredentials []CredentialNeed `json:"missing_credentials,omitempty"`
}

// Failure is AgentLaunchFailure: what the manager (or, for the manager itself, Forge) records.
type Failure struct {
	LaunchID    string  `json:"launch_id"`
	Reason      Reason  `json:"reason"`
	Cause       *Cause  `json:"cause,omitempty"`
	Terminal    bool    `json:"terminal"`
	Lifecycle   string  `json:"lifecycle"`
	Message     string  `json:"message"`
	Attempt     *int    `json:"attempt"`
	MaxAttempts *int    `json:"max_attempts"`
	NextRetryAt *string `json:"next_retry_at"`
	At          string  `json:"at"`
	Source      string  `json:"source"`

	MissingCredentials []CredentialNeed `json:"missing_credentials,omitempty"`
}

// FailureFrom is AgentLaunchFailure.from_event.
func FailureFrom(event Event) Failure {
	reason := ReasonInternalError
	if event.Reason != nil {
		reason = *event.Reason
	}
	lifecycle := "launch_failed"
	if event.Phase == PhaseCrashed {
		lifecycle = "crashed"
	}
	return Failure{
		LaunchID: event.LaunchID, Reason: reason, Cause: event.Cause, Terminal: event.Terminal, Lifecycle: lifecycle,
		Message: event.Message, Attempt: event.Attempt, MaxAttempts: event.MaxAttempts,
		NextRetryAt: event.NextRetryAt, At: event.At, Source: event.Source,
		MissingCredentials: event.MissingCredentials,
	}
}

// Failed builds a failure event; terminal follows the reason unless forced.
func Failed(guildID, agentID, launchID string, reason Reason, message string) Event {
	return FailedWith(guildID, agentID, launchID, reason, "", message)
}

// FailedWith builds a failure event with its cause; terminal is the Verdict.
func FailedWith(guildID, agentID, launchID string, reason Reason, cause Cause, message string) Event {
	r := reason
	return Event{
		GuildID: guildID, AgentID: agentID, LaunchID: launchID, Phase: PhaseFailed,
		Reason: &r, Cause: CausePtr(cause), Terminal: Verdict(reason, cause), Message: CutMessage(message),
		Detail: map[string]any{}, At: Now(), Source: Source,
	}
}

// CausePtr is cause as an optional field: nil for no cause.
func CausePtr(cause Cause) *Cause {
	if cause == "" {
		return nil
	}
	c := cause
	return &c
}

// Preparing stages (PreparingStage).
const (
	StagePackages = "packages"
	StageImage    = "image"
)

// Scope of a retrying event published by a node restarting a crashed process: its attempts count
// the node's restarts, not the launch's.
const (
	DetailScope      = "scope"
	ScopeNodeRestart = "node_restart"
)

// Progress builds a non-failure event (preparing, started, ready).
func Progress(guildID, agentID, launchID string, phase Phase, message string) Event {
	return Event{
		GuildID: guildID, AgentID: agentID, LaunchID: launchID, Phase: phase,
		Message: CutMessage(message), Detail: map[string]any{}, At: Now(), Source: Source,
	}
}

// Now formats the current time the way core's models serialize datetimes (isoformat, UTC).
func Now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00") }

// HeartbeatStatus is HeartbeatStatus.
type HeartbeatStatus string

const (
	HeartbeatOK            HeartbeatStatus = "ok"
	HeartbeatError         HeartbeatStatus = "error"
	HeartbeatStarting      HeartbeatStatus = "starting"
	HeartbeatPendingLaunch HeartbeatStatus = "pending_launch"
	HeartbeatUnknown       HeartbeatStatus = "unknown"
)

// Heartbeat is core's Heartbeat.
type Heartbeat struct {
	CheckTime    string          `json:"checktime"`
	CheckStatus  HeartbeatStatus `json:"checkstatus"`
	ResponseTime string          `json:"responsetime"`
	CheckMeta    map[string]any  `json:"checkmeta"`
	LaunchID     *string         `json:"launch_id"`
	Failure      *Failure        `json:"failure"`
}

// HealthReport is AgentsHealthReport, including its computed guild_health. It has no activity
// field on purpose: Forge sends it only for a failed manager and knows nothing of what agents are
// doing, and Studio reads a report without the activity key as "leave the activity map alone"
// (launch-verdicts-and-agent-status.md, "How the manager publishes it").
type HealthReport struct {
	Agents      map[string]Heartbeat `json:"agents"`
	UserAgents  []string             `json:"user_agents"`
	GuildHealth HeartbeatStatus      `json:"guild_health"`
	// GeneratedAt is when the report was built, by its builder's clock.
	GeneratedAt string `json:"generated_at,omitempty"`
}

// RetryRequest is RetryAgentLaunchRequest.
type RetryRequest struct {
	AgentIDs    []string `json:"agent_ids,omitempty"`
	RequestedBy string   `json:"requested_by"`
}

// StopGuildRequest is core's StopGuildRequest.
type StopGuildRequest struct {
	GuildID string `json:"guild_id"`
	UserID  string `json:"user_id"`
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewLaunchID mints a ULID, as core's new_launch_id does: 48 bits of milliseconds then 80
// random bits, Crockford base32, sortable by time.
func NewLaunchID() string {
	var random [10]byte
	_, _ = rand.Read(random[:])
	ms := uint64(time.Now().UnixMilli())
	// 128 bits: hi holds ms (48) and the first 16 random bits, lo the remaining 64.
	hi := ms<<16 | uint64(binary.BigEndian.Uint16(random[0:2]))
	lo := binary.BigEndian.Uint64(random[2:10])
	var out [26]byte
	for i := 25; i >= 0; i-- {
		out[i] = crockford[lo&0x1f]
		lo = lo>>5 | (hi&0x1f)<<59
		hi >>= 5
	}
	return string(out[:])
}

// Publisher sends launch events and health reports to a guild.
type Publisher struct {
	backend messaging.Backend
	mu      sync.Mutex
	gen     *protocol.GemstoneGenerator
}

// NewPublisher returns a publisher; a nil backend makes every publish a no-op.
func NewPublisher(backend messaging.Backend) (*Publisher, error) {
	gen, err := protocol.NewGemstoneGenerator(0)
	if err != nil {
		return nil, err
	}
	return &Publisher{backend: backend, gen: gen}, nil
}

// Publish sends one launch event to the guild's agent_lifecycle_topic, from the agent it is about.
func (p *Publisher) Publish(ctx context.Context, event Event) error {
	if event.LaunchID == "" || event.GuildID == "" || event.AgentID == "" {
		return nil
	}
	if event.Detail == nil {
		event.Detail = map[string]any{}
	}
	if event.At == "" {
		event.At = Now()
	}
	if event.Source == "" {
		event.Source = Source
	}
	return p.send(ctx, event.GuildID, Topic, event.AgentID, EventFormat, event, protocol.PriorityHigh)
}

// PublishHealthReport sends a health report to the guild's guild_status_topic.
func (p *Publisher) PublishHealthReport(ctx context.Context, guildID, senderID string, report HealthReport) error {
	if report.UserAgents == nil {
		report.UserAgents = []string{}
	}
	if report.GeneratedAt == "" {
		report.GeneratedAt = Now()
	}
	return p.send(ctx, guildID, GuildStatusTopic, senderID, HealthReportFormat, report, protocol.PriorityNormal)
}

// Send sends a typed protocol request as a platform sender.
func (p *Publisher) Send(ctx context.Context, guildID, topic, senderID, format string, payload any) error {
	return p.send(ctx, guildID, topic, senderID, format, payload, protocol.PriorityNormal)
}

func (p *Publisher) send(ctx context.Context, guildID, topic, senderID, format string, payload any, priority protocol.Priority) error {
	if p == nil || p.backend == nil {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	p.mu.Lock()
	gid, err := p.gen.Generate(priority)
	p.mu.Unlock()
	if err != nil {
		return err
	}
	msg := protocol.NewMessageFromGemstoneID(gid)
	msg.Topics = protocol.TopicsFromString(topic)
	sender := senderID
	msg.Sender = protocol.AgentTag{ID: &sender}
	msg.Format = format
	msg.Payload = body
	return p.backend.PublishMessage(ctx, guildID, topic, &msg)
}

// MapLegacyReason maps the reason strings Forge wrote before the typed protocol onto core's.
func MapLegacyReason(legacy string) Reason {
	r := Reason(strings.ToLower(strings.TrimSpace(legacy)))
	if IsKnown(r) {
		return r
	}
	switch r {
	case "dependency_prep_failed", "deps_failed", "uv_sync_failed", "prewarm_failed":
		return ReasonDependencyInstall
	case "image_pull_failed":
		return ReasonImageUnavailable
	case "missing_credentials", "secret_missing":
		return ReasonCredentialMissing
	case "spawn_failed", "launch_failed", "start_failed":
		return ReasonExecFailed
	case "timeout":
		return ReasonLaunchTimeout
	}
	return ReasonInternalError
}
