package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/rustic-ai/forge/forge-go/guild"
	guildstore "github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// The contract helper executes fundamental operations on domain models via stdin/stdout
// to support cross-language contract testing from pytest.
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: contract <parse-guild|parse-agent|build-guild>\n")
		os.Exit(1)
	}

	cmd := os.Args[1]
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading STDIN: %v\n", err)
		os.Exit(1)
	}

	switch cmd {
	case "launch-protocol-samples":
		// Go's launch protocol values, for core's models to validate.
		reason := launchevents.ReasonCredentialMissing
		failed := launchevents.Failed("g-1", "upa-u1", launchevents.NewLaunchID(), reason, "OPENAI_API_KEY is not set")
		secretKey := "OPENAI_API_KEY"
		failed.MissingCredentials = []launchevents.CredentialNeed{{Kind: "secret", Key: &secretKey, Label: "OpenAI API key"}}
		attempt, maxAttempts := 2, 4
		retry := "2026-01-01T00:00:15.000000+00:00"
		retrying := launchevents.Event{
			GuildID: "g-1", AgentID: "a", LaunchID: launchevents.NewLaunchID(), Phase: launchevents.PhaseRetrying,
			Reason: &[]launchevents.Reason{launchevents.ReasonDependencyInstall}[0], Message: "uv sync failed",
			Attempt: &attempt, MaxAttempts: &maxAttempts, NextRetryAt: &retry,
			Detail: map[string]any{"exit_code": 1}, At: launchevents.Now(), Source: launchevents.Source,
		}
		preparing := launchevents.Progress("g-1", "a", launchevents.NewLaunchID(), launchevents.PhasePreparing, "installing dependencies")
		failure := launchevents.FailureFrom(failed)
		launchID := failed.LaunchID
		report := launchevents.HealthReport{
			Agents: map[string]launchevents.Heartbeat{
				"g-1#manager_agent": {
					CheckTime: launchevents.Now(), CheckStatus: launchevents.HeartbeatError,
					ResponseTime: launchevents.Now(), CheckMeta: map[string]any{},
					LaunchID: &launchID, Failure: &failure,
				},
			},
			UserAgents:  []string{},
			GuildHealth: launchevents.HeartbeatError,
		}
		terminal := []launchevents.Reason{}
		for _, r := range launchevents.AllReasons {
			if launchevents.IsTerminal(r) {
				terminal = append(terminal, r)
			}
		}
		recovered := launchevents.Progress("g-1", "a", launchevents.NewLaunchID(), launchevents.PhaseRecovered,
			"the launch is running; the dispatch_timeout failure is withdrawn")
		recovered.Detail["withdrawn_reason"] = string(launchevents.ReasonDispatchTimeout)
		adopted := launchevents.Progress("g-1", "a", launchevents.NewLaunchID(), launchevents.PhaseAdopted,
			"the agent runs under this launch")
		adopted.Detail["generation"] = 5
		adopted.Detail["replaced_launch_id"] = launchevents.NewLaunchID()
		output, _ := json.Marshal(map[string]any{
			"reasons":          launchevents.AllReasons,
			"terminal_reasons": terminal,
			"silence_reasons":  launchevents.SilenceReasons(),
			"evidence_events":  []launchevents.Event{recovered, adopted},
			"events":           []launchevents.Event{failed, retrying, preparing},
			"health_report":    report,
			"retry_request":    launchevents.RetryRequest{RequestedBy: "u1", AgentIDs: []string{"a"}},
			"stop_request":     launchevents.StopGuildRequest{GuildID: "g-1", UserID: "u1"},
			"formats": map[string]string{
				"event":  launchevents.EventFormat,
				"health": launchevents.HealthReportFormat,
				"retry":  launchevents.RetryFormat,
				"stop":   launchevents.StopGuildFormat,
				"remove": launchevents.RemoveAgentFormat,
			},
			"senders":    []string{launchevents.SenderGateway, launchevents.SenderPlatformAPI, launchevents.SenderPlatformCLI},
			"launch_ids": []string{launchevents.NewLaunchID(), launchevents.NewLaunchID()},
		})
		fmt.Print(string(output))

	case "parse-guild":
		var spec protocol.GuildSpec
		if err := json.Unmarshal(input, &spec); err != nil {
			fmt.Fprintf(os.Stderr, "Error unmarshalling GuildSpec: %v\n", err)
			os.Exit(1)
		}
		output, _ := json.Marshal(spec)
		fmt.Print(string(output))

	case "parse-agent":
		var spec protocol.AgentSpec
		if err := json.Unmarshal(input, &spec); err != nil {
			fmt.Fprintf(os.Stderr, "Error unmarshalling AgentSpec: %v\n", err)
			os.Exit(1)
		}
		output, _ := json.Marshal(spec)
		fmt.Print(string(output))

	case "build-guild":
		var spec protocol.GuildSpec
		if err := json.Unmarshal(input, &spec); err != nil {
			fmt.Fprintf(os.Stderr, "Error unmarshalling GuildSpec: %v\n", err)
			os.Exit(1)
		}

		res, err := guild.GuildBuilderFromSpec(&spec).BuildSpec()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error building GuildSpec: %v\n", err)
			os.Exit(1)
		}

		output, _ := json.Marshal(res)
		fmt.Print(string(output))

	case "metastore-write":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: contract metastore-write <sqlite_path>\n")
			os.Exit(1)
		}
		dbPath := os.Args[2]

		var spec protocol.GuildSpec
		if err := json.Unmarshal(input, &spec); err != nil {
			fmt.Fprintf(os.Stderr, "Error unmarshalling GuildSpec: %v\n", err)
			os.Exit(1)
		}

		builtSpec, err := guild.GuildBuilderFromSpec(&spec).BuildSpec()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error building GuildSpec: %v\n", err)
			os.Exit(1)
		}

		// Save to sqlite
		s, err := guildstore.NewGormStore("sqlite", dbPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error opening store: %v\n", err)
			os.Exit(1)
		}

		model := guildstore.FromGuildSpec(builtSpec, "test-org-123", "test-user-123")

		if err := s.CreateGuild(model); err != nil {
			fmt.Fprintf(os.Stderr, "Error saving to store: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Successfully saved guild %s to %s\n", builtSpec.ID, dbPath)

	case "generate-gemstone-ids":
		var req struct {
			Count     int `json:"count"`
			MachineID int `json:"machine_id"`
			Priority  int `json:"priority"`
		}
		if err := json.Unmarshal(input, &req); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		gen, _ := protocol.NewGemstoneGenerator(req.MachineID)

		type result struct {
			IntID          uint64 `json:"int_id"`
			Priority       int    `json:"priority"`
			Timestamp      int64  `json:"timestamp"`
			MachineID      int    `json:"machine_id"`
			SequenceNumber int    `json:"sequence_number"`
		}

		var results []result
		for i := 0; i < req.Count; i++ {
			id, _ := gen.Generate(protocol.Priority(req.Priority))
			results = append(results, result{
				IntID:          id.ToInt(),
				Priority:       int(id.Priority),
				Timestamp:      id.Timestamp,
				MachineID:      id.MachineID,
				SequenceNumber: id.SequenceNumber,
			})
		}

		out, _ := json.Marshal(results)
		fmt.Print(string(out))

	case "parse-gemstone-ids":
		var ids []uint64
		if err := json.Unmarshal(input, &ids); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		type result struct {
			Priority       int   `json:"priority"`
			Timestamp      int64 `json:"timestamp"`
			MachineID      int   `json:"machine_id"`
			SequenceNumber int   `json:"sequence_number"`
		}

		var results []result
		for _, idInt := range ids {
			id, _ := protocol.ParseGemstoneID(idInt)
			results = append(results, result{
				Priority:       int(id.Priority),
				Timestamp:      id.Timestamp,
				MachineID:      id.MachineID,
				SequenceNumber: id.SequenceNumber,
			})
		}
		out, _ := json.Marshal(results)
		fmt.Print(string(out))

	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", cmd)
		os.Exit(1)
	}
}
