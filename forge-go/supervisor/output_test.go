package supervisor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type outputFailure struct{}

func (outputFailure) Read([]byte) (int, error) { return 0, errors.New("reader failed") }

func TestDrainAgentOutput(t *testing.T) {
	for _, size := range []int{10, 65536, 65537, 3 * 1024 * 1024} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil)).With("agent_id", "test-agent")
		drainAgentOutput(strings.NewReader("hello\n"+strings.Repeat("x", size)+"\nmarker\nlast"), logger, slog.LevelInfo, "agent_stdout", nil)
		output := logs.String()
		if !strings.Contains(output, `"msg":"marker"`) || !strings.Contains(output, `"msg":"last"`) || !strings.Contains(output, `"agent_id":"test-agent"`) {
			t.Fatalf("missing output for size %d", size)
		}
		if strings.Count(output, "x") != size {
			t.Fatalf("lost output for size %d", size)
		}
		if size >= agentOutputChunkSize && !strings.Contains(output, `"log_fragment":true`) {
			t.Fatal("missing fragment marker")
		}
	}
	var logs bytes.Buffer
	drainAgentOutput(outputFailure{}, slog.New(slog.NewJSONHandler(&logs, nil)), slog.LevelError, "agent_stderr", nil)
	if !strings.Contains(logs.String(), "reader failed") {
		t.Fatal("reader failure not logged")
	}
	logs.Reset()
	drainAgentOutput(strings.NewReader(""), slog.New(slog.NewJSONHandler(&logs, nil)), slog.LevelInfo, "agent_stdout", nil)
	if logs.Len() != 0 {
		t.Fatal("EOF logged as error")
	}
}

func TestOversizedAgentOutputDoesNotBlockChild(t *testing.T) {
	if os.Getenv("FORGE_OUTPUT_TEST_CHILD") == "1" {
		_, _ = io.WriteString(os.Stdout, strings.Repeat("x", 3*1024*1024)+"\ncompletion-marker\n")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOversizedAgentOutputDoesNotBlockChild$")
	cmd.Env = append(os.Environ(), "FORGE_OUTPUT_TEST_CHILD=1")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	drainAgentOutput(pipe, slog.New(slog.NewJSONHandler(&logs, nil)), slog.LevelInfo, "agent_stdout", nil)
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "completion-marker") {
		t.Fatal("child did not complete")
	}
}
