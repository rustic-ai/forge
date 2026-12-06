package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/stretchr/testify/require"
)

type stubSupervisor struct {
	launched bool
	launch   envvars.AgentLaunch
}

func (s *stubSupervisor) Launch(ctx context.Context, guildID string, agentSpec *protocol.AgentSpec, reg *registry.Registry, launch envvars.AgentLaunch) error {
	_ = ctx
	_ = guildID
	_ = agentSpec
	_ = reg
	s.launch = launch
	s.launched = true
	return nil
}

func (s *stubSupervisor) Stop(ctx context.Context, guildID, agentID string) error {
	_ = ctx
	_ = guildID
	_ = agentID
	return nil
}

func (s *stubSupervisor) Status(ctx context.Context, guildID, agentID string) (string, error) {
	_ = ctx
	_ = guildID
	_ = agentID
	return "running", nil
}

func (s *stubSupervisor) StopAll(ctx context.Context) error {
	_ = ctx
	return nil
}

func loadDispatcherTestRegistry(t *testing.T, content string) *registry.Registry {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	reg, err := registry.Load(path, nil)
	require.NoError(t, err)
	return reg
}

func TestDispatchingSupervisorAllowsSupervisorZMQForNonProcessRuntime(t *testing.T) {
	reg := loadDispatcherTestRegistry(t, `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: docker
    image: "busybox:latest"
`)

	dockerSup := &stubSupervisor{}
	dispatcher := NewDispatchingSupervisor("", "direct", nil, dockerSup, nil)

	err := dispatcher.Launch(
		context.Background(),
		"guild-1",
		&protocol.AgentSpec{ID: "agent-1", ClassName: "rustic_ai.core.test.Agent"},
		reg,
		envvars.AgentLaunch{LaunchID: "L1", Env: []string{protocol.EnvForgeAgentTransport + "=" + string(protocol.AgentTransportSupervisorZMQ)}},
	)
	require.NoError(t, err)
	require.True(t, dockerSup.launched)
}
