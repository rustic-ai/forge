package supervisor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustic-ai/forge/forge-go/helper/envvars"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/secrets"
)

// fakeDockerDaemon answers the calls a container launch makes. Its image pull blocks until
// release is closed, so a test can stop the agent mid-pull.
type fakeDockerDaemon struct {
	pulling   chan struct{}
	release   chan struct{}
	pullOnce  sync.Once
	creates   atomic.Int32
	starts    atomic.Int32
	removes   atomic.Int32
	imageHere bool
}

func newFakeDockerDaemon(t *testing.T, imageHere bool) (*fakeDockerDaemon, *client.Client) {
	t.Helper()
	fake := &fakeDockerDaemon{pulling: make(chan struct{}), release: make(chan struct{}), imageHere: imageHere}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithAPIVersion("1.44"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	return fake, cli
}

func (f *fakeDockerDaemon) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
		if f.imageHere {
			_, _ = w.Write([]byte(`{"Id":"sha256:abc"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such image"}`))
	case strings.HasSuffix(path, "/images/create"):
		f.pullOnce.Do(func() { close(f.pulling) })
		<-f.release
		_, _ = w.Write([]byte(`{"status":"pulled"}`))
	case strings.HasSuffix(path, "/containers/create"):
		f.creates.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"container-1","Warnings":[]}`))
	case strings.HasSuffix(path, "/start"):
		f.starts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.Contains(path, "/containers/"):
		f.removes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func newTestDockerSupervisor(t *testing.T, cli *client.Client) *DockerSupervisor {
	t.Helper()
	dataDir := t.TempDir()
	d := &DockerSupervisor{
		cli: cli, managed: make(map[string]*ManagedAgent), bridges: make(map[string]*AgentMessagingBridge),
		defaultTransport: protocol.AgentTransportDirect, zmqBridgeMode: BridgeTransportIPC,
		dataDir: dataDir, orgID: "org-1", nodeID: "node-1",
	}
	d.launchFiles = newLaunchFiles(dataDir, d.nodeID, d.orgID)
	return d
}

const dockerTestRegistry = `
entries:
  - id: TestAgent
    class_name: "rustic_ai.core.test.Agent"
    runtime: docker
    image: "example.test/agent:1"
    executable: "/bin/true"
`

// A stop that arrives while the image is pulled ends the launch: no container is created, so
// none starts after the stop and leaks.
func TestDockerLaunch_StopDuringPullCreatesNoContainer(t *testing.T) {
	fake, cli := newFakeDockerDaemon(t, false)
	d := newTestDockerSupervisor(t, cli)
	reg := loadDispatcherTestRegistry(t, dockerTestRegistry)
	agentSpec := protocol.AgentSpec{ID: "agent-docker", Name: "Docker", ClassName: "rustic_ai.core.test.Agent"}
	guild := &protocol.GuildSpec{ID: "guild-docker", Name: "Docker guild", Description: "d", Agents: []protocol.AgentSpec{agentSpec}}
	launch := buildTestLaunch(t, guild, &agentSpec, protocol.CredentialRequirements{}, secrets.NewEnvSecretProvider())

	done := make(chan error, 1)
	go func() { done <- d.Launch(context.Background(), guild.ID, &agentSpec, reg, launch) }()

	select {
	case <-fake.pulling:
	case <-time.After(5 * time.Second):
		t.Fatal("the launch never pulled the image")
	}
	require.NoError(t, d.Stop(context.Background(), guild.ID, agentSpec.ID))
	close(fake.release)

	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the launch did not return")
	}
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrLaunchStopped), err)
	assert.Zero(t, fake.creates.Load(), "no container is created after a stop")
	assert.Zero(t, fake.starts.Load())
	state, statusErr := d.Status(context.Background(), guild.ID, agentSpec.ID)
	require.NoError(t, statusErr)
	assert.Equal(t, string(StateStopped), state)
	_, launchManaged := d.ManagedLaunch(guild.ID, agentSpec.ID)
	assert.False(t, launchManaged)
}

// A launch whose manifest is gone is refused before the bind: Docker would otherwise create a
// root-owned directory where the file was.
func TestDockerLaunch_RefusesAMissingLaunchFile(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, path string){
		"missing": func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) },
		"directory": func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake, cli := newFakeDockerDaemon(t, false)
			d := newTestDockerSupervisor(t, cli)
			reg := loadDispatcherTestRegistry(t, dockerTestRegistry)
			agentSpec := protocol.AgentSpec{ID: "agent-docker", Name: "Docker", ClassName: "rustic_ai.core.test.Agent"}
			guild := &protocol.GuildSpec{ID: "guild-docker", Name: "Docker guild", Description: "d", Agents: []protocol.AgentSpec{agentSpec}}
			launch := buildTestLaunch(t, guild, &agentSpec, protocol.CredentialRequirements{}, secrets.NewEnvSecretProvider())

			done := make(chan error, 1)
			go func() { done <- d.Launch(context.Background(), guild.ID, &agentSpec, reg, launch) }()
			<-fake.pulling
			d.mu.RLock()
			path := d.managed[scopedAgentKey(guild.ID, agentSpec.ID)].LaunchFile
			d.mu.RUnlock()
			require.NotEmpty(t, path)
			replace(t, path)
			close(fake.release)

			err := <-done
			require.Error(t, err)
			assert.Equal(t, launchevents.ReasonInternalError, LaunchFailureReason(err, ""))
			assert.Contains(t, err.Error(), "launch manifest")
			assert.Zero(t, fake.creates.Load(), "no container binds a missing manifest")
		})
	}
}

// A fence while the image is pulled leaves the launch fenced, not stopped: it stays listed until
// its stop arrives, and no container is created (B12).
func TestDockerLaunch_AFenceDuringPullKeepsTheLaunchFenced(t *testing.T) {
	fake, cli := newFakeDockerDaemon(t, false)
	d := newTestDockerSupervisor(t, cli)
	reg := loadDispatcherTestRegistry(t, dockerTestRegistry)
	agentSpec := protocol.AgentSpec{ID: "agent-docker", Name: "Docker", ClassName: "rustic_ai.core.test.Agent"}
	guild := &protocol.GuildSpec{ID: "guild-docker", Name: "Docker guild", Description: "d", Agents: []protocol.AgentSpec{agentSpec}}
	launch := buildTestLaunch(t, guild, &agentSpec, protocol.CredentialRequirements{}, secrets.NewEnvSecretProvider())

	done := make(chan error, 1)
	go func() { done <- d.Launch(context.Background(), guild.ID, &agentSpec, reg, launch) }()
	<-fake.pulling
	d.Fence(context.Background())
	close(fake.release)

	err := <-done
	assert.ErrorIs(t, err, ErrLaunchStopped)
	assert.Zero(t, fake.creates.Load())
	got := d.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, StateFenced, got[0].State, "listed as fenced until its stop")
	require.NoError(t, d.Stop(context.Background(), guild.ID, agentSpec.ID))
	assert.Empty(t, d.ListManaged())
}

// A launch that fails before its container runs is listed failed with its reason (B14).
func TestDockerLaunch_ListsALaunchFailureWithItsReason(t *testing.T) {
	_, cli := newFakeDockerDaemon(t, true)
	d := newTestDockerSupervisor(t, cli)
	reg := loadDispatcherTestRegistry(t, "entries: []\n")
	spec := &protocol.AgentSpec{ID: "a1", ClassName: "rustic_ai.missing.Agent"}

	require.Error(t, d.Launch(context.Background(), "g1", spec, reg, envvars.AgentLaunch{LaunchID: "L1", Generation: 1}))

	got := d.ListManaged()
	require.Len(t, got, 1)
	assert.Equal(t, StateFailed, got[0].State)
	assert.Equal(t, string(launchevents.ReasonAgentClassNotFound), got[0].Reason)
}

// The orphan sweep runs before the node writes its first record, so a Docker daemon that hangs
// can't hold the node's start: the sweep gives up after its timeout (B20).
func TestSweepDockerOrphans_GivesUpOnAHungDaemon(t *testing.T) {
	hang := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.WriteHeader(http.StatusOK)
			return
		}
		<-hang
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(hang) })
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	previous := dockerSweepTimeout
	dockerSweepTimeout = 200 * time.Millisecond
	t.Cleanup(func() { dockerSweepTimeout = previous })

	started := time.Now()
	err := SweepDockerOrphans(context.Background(), "node-1")
	assert.Less(t, time.Since(started), 3*time.Second)
	assert.Error(t, err)
}
