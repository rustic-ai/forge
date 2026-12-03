package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/lockedenv"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

// Agents of one class with different requirements get different locks; the
// launched guild finds each by its agent name, which survives launch even
// though the blueprint gives no ids.
func TestMaterializedLaunchAttachesLocksByAgentName(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	manifest := app.Manifest{
		ID: "com.example.echo", Version: "1.0.0",
		Files: map[string]string{"locks/echo-agent.txt": "aaa", "locks/echo-agent-2.txt": "bbb", "locks/other.txt": "ccc"},
		Locks: &app.LockSet{
			Python:       "3.13",
			Environments: map[string]string{"other.Single": "locks/other.txt"},
			Agents:       map[string]string{"Plain": "locks/echo-agent.txt", "Extra": "locks/echo-agent-2.txt"},
		},
	}
	manifestJSON, err := manifestJSONB(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.db.CreateAppInstall(&store.AppInstall{AppID: manifest.ID, Version: manifest.Version, BlueprintID: "bp-locks", Manifest: manifestJSON}); err != nil {
		t.Fatal(err)
	}
	blueprint := &store.Blueprint{ID: "bp-locks", Name: "Echo", Version: "1.0.0", Spec: store.JSONB{
		"name": "Echo", "description": "Echoes",
		"agents": []interface{}{
			map[string]interface{}{"name": "Plain", "description": "p", "class_name": testAppAgentClass},
			map[string]interface{}{"name": "Extra", "description": "e", "class_name": testAppAgentClass, "forge_extra_deps": []interface{}{"rich"}},
			map[string]interface{}{"name": "Single", "description": "s", "class_name": "other.Single"},
		},
	}}
	launch, err := materializeBlueprintLaunch(env.db, blueprint, LaunchGuildFromBlueprintRequest{GuildName: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, agent := range launch.Spec.Agents {
		if agent.ID == "" || agent.ForgeLock == nil {
			t.Fatalf("agent %s: id %q, lock %+v", agent.Name, agent.ID, agent.ForgeLock)
		}
		if agent.ForgeLock.Python != "3.13" {
			t.Fatalf("lock python = %q", agent.ForgeLock.Python)
		}
		files[agent.Name] = agent.ForgeLock.File
	}
	if files["Plain"] != "locks/echo-agent.txt" || files["Extra"] != "locks/echo-agent-2.txt" || files["Single"] != "locks/other.txt" {
		t.Fatalf("locks = %v", files)
	}
}

// recordStatusStore is a status store that holds environment records, as
// the Redis and NATS stores do.
type recordStatusStore struct {
	supervisor.AgentStatusStore
	records map[string]*lockedenv.Record
}

func (r *recordStatusStore) WriteEnvironment(_ context.Context, guildID, agentID string, record *lockedenv.Record) error {
	r.records[guildID+":"+agentID] = record
	return nil
}

func (r *recordStatusStore) GetEnvironment(_ context.Context, guildID, agentID string) (*lockedenv.Record, error) {
	return r.records[guildID+":"+agentID], nil
}

// The SBOM describes agents built on other nodes from their records.
func TestGuildSBOMReadsNodeRecords(t *testing.T) {
	env := newAppTestEnv(t, emptyHostRegistry)
	forgepath.SetHome(os.Getenv("FORGE_HOME"))
	t.Cleanup(func() { forgepath.SetHome("") })
	lock := &protocol.AgentLock{App: "com.example.echo", Version: "1.0.0", File: "locks/echo-agent.txt", SHA256: "abc"}
	spec := &protocol.GuildSpec{ID: "guild-sbom", Name: "Echo", Agents: []protocol.AgentSpec{
		{ID: "remote", Name: "Remote", ClassName: testAppAgentClass, ForgeLock: lock},
		{ID: "pending", Name: "Pending", ClassName: testAppAgentClass, ForgeLock: lock},
	}}
	if err := env.db.CreateGuild(store.FromGuildSpec(spec, "org-1", "user-1")); err != nil {
		t.Fatal(err)
	}
	records := &recordStatusStore{records: map[string]*lockedenv.Record{
		"guild-sbom:remote": {Node: "node-b", Environment: lockedenv.Environment{
			App: lock.App, Version: lock.Version, LockHash: "abc", Status: lockedenv.StatusLocked,
			Packages: []string{"echo-agent==1.0.0"}, BuiltAt: "2026-01-01T00:00:00Z",
		}},
	}}
	server := &Server{store: env.db, statusStore: records}
	req := httptest.NewRequest(http.MethodGet, "/api/guilds/guild-sbom/sbom", nil)
	req.SetPathValue("id", "guild-sbom")
	rec := httptest.NewRecorder()
	server.HandleGuildSBOM(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"pkg:pypi/echo-agent@1.0.0"`, `"rustic:node:remote"`, `"node-b"`, `"rustic:environment:pending"`, `"not-built"`} {
		if !strings.Contains(body, want) {
			t.Errorf("SBOM lacks %s:\n%s", want, body)
		}
	}
}
