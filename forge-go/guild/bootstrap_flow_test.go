package guild

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

func registerBootstrapAgentFixtures(t *testing.T, db store.Store, spec *protocol.GuildSpec) {
	t.Helper()
	seen := map[string]bool{}
	for _, agent := range spec.Agents {
		if seen[agent.ClassName] {
			continue
		}
		seen[agent.ClassName] = true
		if err := db.RegisterAgent(&store.CatalogAgentEntry{
			QualifiedClassName: agent.ClassName,
			AgentName:          agent.Name,
		}); err != nil {
			t.Fatalf("register agent fixture %q: %v", agent.ClassName, err)
		}
	}
}

// seedAgentBinding stores an organization profile whose spec is dep: an
// agent's dependency_map holds only bindings Forge made from a profile.
func seedAgentBinding(t *testing.T, db store.Store, orgID, profileID string, dep protocol.DependencySpec) {
	t.Helper()
	implID := "test.dep." + profileID
	deptest.Implementation(t, db, dependencies.Implementation{ID: implID, ClassName: dep.ClassName, ProvidedType: dep.ProvidedType})
	deptest.Profile(t, db, orgID, profileID, implID, dep.Properties, nil)
}

func TestBootstrap_Flow_PersistsRoutesAndEnqueuesSpawn(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	routeTimes := 1
	spec := &protocol.GuildSpec{
		ID:          "bootstrap-flow-guild",
		Name:        "Bootstrap Flow",
		Description: "Verifies bootstrap lifecycle",
		Properties: map[string]interface{}{
			"messaging": map[string]interface{}{
				"backend_module": "rustic_ai.redis.messaging.backend",
				"backend_class":  "RedisMessagingBackend",
				"backend_config": map[string]interface{}{
					"redis_client": map[string]interface{}{"host": "redis", "port": "6379", "db": 0},
				},
			},
		},
		Agents: []protocol.AgentSpec{
			{
				ID:          "bootstrap-flow-guild#a-0",
				Name:        "Echo Agent",
				Description: "Echo",
				ClassName:   "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
			},
		},
		Routes: &protocol.RoutingSlip{
			Steps: []protocol.RoutingRule{
				{
					AgentType:  strPtr("rustic_ai.core.agents.utils.user_proxy_agent.UserProxyAgent"),
					MethodName: strPtr("unwrap_and_forward_message"),
					Destination: &protocol.RoutingDestination{
						Topics: protocol.TopicsFromSlice([]string{"echo_topic"}),
					},
					RouteTimes: &routeTimes,
				},
			},
		},
	}

	registerBootstrapAgentFixtures(t, db, spec)
	_, err = Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-bootstrap", "user-bootstrap")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	guildModel, err := db.GetGuild("bootstrap-flow-guild")
	if err != nil {
		t.Fatalf("get guild: %v", err)
	}
	if len(guildModel.Routes) != 1 {
		t.Fatalf("expected 1 persisted route, got %d", len(guildModel.Routes))
	}

	raw, err := rdb.RPop(ctx, "forge:control:requests").Result()
	if err != nil {
		t.Fatalf("pop control request: %v", err)
	}

	var wrapper struct {
		Command string                `json:"command"`
		Payload protocol.SpawnRequest `json:"payload"`
	}
	if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
		t.Fatalf("decode control wrapper: %v", err)
	}

	if wrapper.Command != "spawn" {
		t.Fatalf("expected spawn command, got %q", wrapper.Command)
	}
	if wrapper.Payload.AgentSpec.ID != "bootstrap-flow-guild#manager_agent" {
		t.Fatalf("unexpected manager id: %s", wrapper.Payload.AgentSpec.ID)
	}
	if wrapper.Payload.AgentSpec.ClassName != GuildManagerClassName {
		t.Fatalf("unexpected manager class: %s", wrapper.Payload.AgentSpec.ClassName)
	}
	if _, ok := wrapper.Payload.AgentSpec.Properties["database_url"]; ok {
		t.Fatalf("manager spawn payload should not include database_url")
	}
	if _, ok := wrapper.Payload.AgentSpec.Properties["manager_api_base_url"]; !ok {
		t.Fatalf("manager spawn payload missing manager_api_base_url")
	}

	// The manager carries no copy of the guild spec: it reads the guild it launches from the store.
	if _, ok := wrapper.Payload.ClientProperties["guild_spec"]; ok {
		t.Fatalf("spawn payload must not carry client_properties.guild_spec")
	}
	if _, ok := wrapper.Payload.AgentSpec.Properties["guild_spec"]; ok {
		t.Fatalf("manager properties must not carry guild_spec")
	}
	if wrapper.Payload.LaunchID == "" {
		t.Fatalf("expected the manager spawn to carry a launch id")
	}
	launchedModel, err := db.GetGuild(wrapper.Payload.GuildID)
	if err != nil {
		t.Fatalf("load the guild the manager launches: %v", err)
	}
	spawnedSpec := store.ToGuildSpec(launchedModel)
	if spawnedSpec.Routes == nil || len(spawnedSpec.Routes.Steps) != 1 {
		t.Fatalf("expected spawned guild_spec to include one route")
	}
}

func TestBootstrap_Flow_NormalizesSpawnedGuildSpecIDs(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	spec := &protocol.GuildSpec{
		Name:        "Bootstrap ID Normalize",
		Description: "Verifies runtime spec id propagation",
		Properties: map[string]interface{}{
			"messaging": map[string]interface{}{
				"backend_module": "rustic_ai.redis.messaging.backend",
				"backend_class":  "RedisMessagingBackend",
				"backend_config": map[string]interface{}{
					"redis_client": map[string]interface{}{"host": "redis", "port": "6379", "db": 0},
				},
			},
		},
		Agents: []protocol.AgentSpec{
			{
				Name:        "Echo Agent",
				Description: "Echo",
				ClassName:   "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
			},
		},
	}

	registerBootstrapAgentFixtures(t, db, spec)
	guildModel, err := Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-bootstrap", "user-bootstrap")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	raw, err := rdb.RPop(ctx, "forge:control:requests").Result()
	if err != nil {
		t.Fatalf("pop control request: %v", err)
	}

	var wrapper struct {
		Command string                `json:"command"`
		Payload protocol.SpawnRequest `json:"payload"`
	}
	if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
		t.Fatalf("decode control wrapper: %v", err)
	}

	// The manager carries no copy of the guild spec: it reads the guild it launches from the store.
	if _, ok := wrapper.Payload.ClientProperties["guild_spec"]; ok {
		t.Fatalf("spawn payload must not carry client_properties.guild_spec")
	}
	if _, ok := wrapper.Payload.AgentSpec.Properties["guild_spec"]; ok {
		t.Fatalf("manager properties must not carry guild_spec")
	}
	if wrapper.Payload.LaunchID == "" {
		t.Fatalf("expected the manager spawn to carry a launch id")
	}
	launchedModel, err := db.GetGuild(wrapper.Payload.GuildID)
	if err != nil {
		t.Fatalf("load the guild the manager launches: %v", err)
	}
	spawnedSpec := store.ToGuildSpec(launchedModel)

	if spawnedSpec.ID != guildModel.ID {
		t.Fatalf("expected spawned guild spec id %q, got %q", guildModel.ID, spawnedSpec.ID)
	}
	if len(spawnedSpec.Agents) != 1 {
		t.Fatalf("expected one agent in spawned guild spec")
	}
	if spawnedSpec.Agents[0].ID != guildModel.ID+"#a-0" {
		t.Fatalf("expected spawned agent id %q, got %q", guildModel.ID+"#a-0", spawnedSpec.Agents[0].ID)
	}

	agentModel, err := db.GetAgent(guildModel.ID, guildModel.ID+"#a-0")
	if err != nil {
		t.Fatalf("get persisted agent: %v", err)
	}
	if agentModel.GuildID == nil || *agentModel.GuildID != guildModel.ID {
		t.Fatalf("persisted agent guild id mismatch")
	}
}

func TestBootstrap_Flow_PersistsResolvedFilesystemPathBase(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	globalRoot := filepath.Join(t.TempDir(), "workspaces")
	t.Setenv(forgeFilesystemGlobalRootEnv, globalRoot)

	spec := &protocol.GuildSpec{
		ID:          "bootstrap-fs-guild",
		Name:        "Bootstrap FS",
		Description: "Verifies filesystem path propagation",
		DependencyMap: map[string]protocol.DependencySpec{
			"filesystem": {
				ClassName: "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver",
				Properties: map[string]interface{}{
					"path_base": "uploads",
					"protocol":  "file",
				},
			},
		},
		Agents: []protocol.AgentSpec{
			{
				ID:          "bootstrap-fs-guild#a-0",
				Name:        "Worker",
				Description: "worker",
				ClassName:   "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
				DependencyMap: map[string]protocol.DependencySpec{
					"filesystem": {
						ClassName: "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver",
						Properties: map[string]interface{}{
							"path_base": "private",
						},
					},
				},
			},
		},
	}

	seedAgentBinding(t, db, "org-bootstrap", "bootstrap-fs-guild-private", spec.Agents[0].DependencyMap["filesystem"])
	registerBootstrapAgentFixtures(t, db, spec)
	_, err = Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-bootstrap", "user-bootstrap")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	guildModel, err := db.GetGuild("bootstrap-fs-guild")
	if err != nil {
		t.Fatalf("get guild: %v", err)
	}

	storedSpec := store.ToGuildSpec(guildModel)
	fsDep, ok := storedSpec.DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected persisted filesystem dependency")
	}
	if got, _ := fsDep.Properties["path_base"].(string); got != filepath.Join(globalRoot, "uploads") {
		t.Fatalf("expected persisted path_base %q, got %q", filepath.Join(globalRoot, "uploads"), got)
	}
	if len(storedSpec.Agents) != 1 {
		t.Fatalf("expected one persisted agent")
	}
	agentDep, ok := storedSpec.Agents[0].DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected persisted agent filesystem dependency")
	}
	if got, _ := agentDep.Properties["path_base"].(string); got != filepath.Join(globalRoot, "private") {
		t.Fatalf("expected persisted agent path_base %q, got %q", filepath.Join(globalRoot, "private"), got)
	}

	raw, err := rdb.RPop(ctx, "forge:control:requests").Result()
	if err != nil {
		t.Fatalf("pop control request: %v", err)
	}

	var wrapper struct {
		Command string                `json:"command"`
		Payload protocol.SpawnRequest `json:"payload"`
	}
	if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
		t.Fatalf("decode control wrapper: %v", err)
	}

	// The manager carries no copy of the guild spec: it reads the guild it launches from the store.
	if _, ok := wrapper.Payload.ClientProperties["guild_spec"]; ok {
		t.Fatalf("spawn payload must not carry client_properties.guild_spec")
	}
	if _, ok := wrapper.Payload.AgentSpec.Properties["guild_spec"]; ok {
		t.Fatalf("manager properties must not carry guild_spec")
	}
	if wrapper.Payload.LaunchID == "" {
		t.Fatalf("expected the manager spawn to carry a launch id")
	}
	launchedModel, err := db.GetGuild(wrapper.Payload.GuildID)
	if err != nil {
		t.Fatalf("load the guild the manager launches: %v", err)
	}
	spawnedSpec := store.ToGuildSpec(launchedModel)

	spawnedDep, ok := spawnedSpec.DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected spawned filesystem dependency")
	}
	if got, _ := spawnedDep.Properties["path_base"].(string); got != filepath.Join(globalRoot, "uploads") {
		t.Fatalf("expected spawned path_base %q, got %q", filepath.Join(globalRoot, "uploads"), got)
	}
	if len(spawnedSpec.Agents) != 1 {
		t.Fatalf("expected one spawned agent")
	}
	spawnedAgentDep, ok := spawnedSpec.Agents[0].DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected spawned agent filesystem dependency")
	}
	if got, _ := spawnedAgentDep.Properties["path_base"].(string); got != filepath.Join(globalRoot, "private") {
		t.Fatalf("expected spawned agent path_base %q, got %q", filepath.Join(globalRoot, "private"), got)
	}
}

func TestBootstrap_Flow_PersistsResolvedS3FilesystemPathBase(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	t.Setenv(forgeFilesystemGlobalRootEnv, "s3://forge-bucket/root")

	spec := &protocol.GuildSpec{
		ID:          "bootstrap-s3-guild",
		Name:        "Bootstrap S3",
		Description: "Verifies object store filesystem path propagation",
		DependencyMap: map[string]protocol.DependencySpec{
			"filesystem": {
				ClassName: "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver",
				Properties: map[string]interface{}{
					"path_base": "uploads",
				},
			},
		},
		Agents: []protocol.AgentSpec{
			{
				ID:          "bootstrap-s3-guild#a-0",
				Name:        "Worker",
				Description: "worker",
				ClassName:   "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
				DependencyMap: map[string]protocol.DependencySpec{
					"filesystem": {
						ClassName: "rustic_ai.core.guild.agent_ext.depends.filesystem.FileSystemResolver",
						Properties: map[string]interface{}{
							"path_base": "private",
						},
					},
				},
			},
		},
	}

	seedAgentBinding(t, db, "org-bootstrap", "bootstrap-s3-guild-private", spec.Agents[0].DependencyMap["filesystem"])
	registerBootstrapAgentFixtures(t, db, spec)
	_, err = Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-bootstrap", "user-bootstrap")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	guildModel, err := db.GetGuild("bootstrap-s3-guild")
	if err != nil {
		t.Fatalf("get guild: %v", err)
	}

	storedSpec := store.ToGuildSpec(guildModel)
	fsDep, ok := storedSpec.DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected persisted filesystem dependency")
	}
	if got, _ := fsDep.Properties["protocol"].(string); got != "s3" {
		t.Fatalf("expected persisted protocol %q, got %q", "s3", got)
	}
	if got, _ := fsDep.Properties["path_base"].(string); got != "s3://forge-bucket/root/uploads" {
		t.Fatalf("expected persisted path_base %q, got %q", "s3://forge-bucket/root/uploads", got)
	}
	if len(storedSpec.Agents) != 1 {
		t.Fatalf("expected one persisted agent")
	}
	agentDep, ok := storedSpec.Agents[0].DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected persisted agent filesystem dependency")
	}
	if got, _ := agentDep.Properties["protocol"].(string); got != "s3" {
		t.Fatalf("expected persisted agent protocol %q, got %q", "s3", got)
	}
	if got, _ := agentDep.Properties["path_base"].(string); got != "s3://forge-bucket/root/private" {
		t.Fatalf("expected persisted agent path_base %q, got %q", "s3://forge-bucket/root/private", got)
	}

	raw, err := rdb.RPop(ctx, "forge:control:requests").Result()
	if err != nil {
		t.Fatalf("pop control request: %v", err)
	}

	var wrapper struct {
		Command string                `json:"command"`
		Payload protocol.SpawnRequest `json:"payload"`
	}
	if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
		t.Fatalf("decode control wrapper: %v", err)
	}

	// The manager carries no copy of the guild spec: it reads the guild it launches from the store.
	if _, ok := wrapper.Payload.ClientProperties["guild_spec"]; ok {
		t.Fatalf("spawn payload must not carry client_properties.guild_spec")
	}
	if _, ok := wrapper.Payload.AgentSpec.Properties["guild_spec"]; ok {
		t.Fatalf("manager properties must not carry guild_spec")
	}
	if wrapper.Payload.LaunchID == "" {
		t.Fatalf("expected the manager spawn to carry a launch id")
	}
	launchedModel, err := db.GetGuild(wrapper.Payload.GuildID)
	if err != nil {
		t.Fatalf("load the guild the manager launches: %v", err)
	}
	spawnedSpec := store.ToGuildSpec(launchedModel)

	spawnedDep, ok := spawnedSpec.DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected spawned filesystem dependency")
	}
	if got, _ := spawnedDep.Properties["protocol"].(string); got != "s3" {
		t.Fatalf("expected spawned protocol %q, got %q", "s3", got)
	}
	if got, _ := spawnedDep.Properties["path_base"].(string); got != "s3://forge-bucket/root/uploads" {
		t.Fatalf("expected spawned path_base %q, got %q", "s3://forge-bucket/root/uploads", got)
	}
	if len(spawnedSpec.Agents) != 1 {
		t.Fatalf("expected one spawned agent")
	}
	spawnedAgentDep, ok := spawnedSpec.Agents[0].DependencyMap["filesystem"]
	if !ok {
		t.Fatalf("expected spawned agent filesystem dependency")
	}
	if got, _ := spawnedAgentDep.Properties["protocol"].(string); got != "s3" {
		t.Fatalf("expected spawned agent protocol %q, got %q", "s3", got)
	}
	if got, _ := spawnedAgentDep.Properties["path_base"].(string); got != "s3://forge-bucket/root/private" {
		t.Fatalf("expected spawned agent path_base %q, got %q", "s3://forge-bucket/root/private", got)
	}
}

// TestBootstrap_Flow_PersistsForgeExtraDeps covers the launch path an actual guild takes:
// Bootstrap builds store.AgentModel values inline in buildModels rather than going through
// store.FromAgentSpec, so a new AgentSpec field has to be wired in both places. The guild
// store is the authoritative copy of forge_extra_deps (rustic-ai core drops the key when
// a spec round-trips through the Python guild manager), so if Bootstrap fails to persist
// it the field is gone before any agent is ever spawned.
func TestBootstrap_Flow_PersistsForgeExtraDeps(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "extra-deps.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	spec := &protocol.GuildSpec{
		ID:          "extra-deps-guild",
		Name:        "Extra Deps",
		Description: "Verifies forge_extra_deps persistence",
		Agents: []protocol.AgentSpec{
			{
				ID:             "extra-deps-guild#analyst",
				Name:           "Analyst",
				Description:    "Owns a plugin package",
				ClassName:      "rustic_ai.core.agents.planners.todolist_agent.TodoListAgent",
				ForgeExtraDeps: []string{"rusticai-pandas-analyst"},
			},
			{
				ID:          "extra-deps-guild#plain",
				Name:        "Plain",
				Description: "Needs no extra packages",
				ClassName:   "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
			},
		},
	}

	registerBootstrapAgentFixtures(t, db, spec)
	if _, err := Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-extra-deps", "user-extra-deps"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	guildModel, err := db.GetGuild("extra-deps-guild")
	if err != nil {
		t.Fatalf("get guild: %v", err)
	}

	found := map[string][]string{}
	for _, a := range guildModel.Agents {
		found[a.ID] = []string(a.ForgeExtraDeps)
	}

	analyst, ok := found["extra-deps-guild#analyst"]
	if !ok {
		t.Fatalf("analyst agent was not persisted; got %v", found)
	}
	if len(analyst) != 1 || analyst[0] != "rusticai-pandas-analyst" {
		t.Errorf("analyst ForgeExtraDeps = %v, want [rusticai-pandas-analyst]", analyst)
	}
	if plain := found["extra-deps-guild#plain"]; len(plain) != 0 {
		t.Errorf("sibling agent should have no ForgeExtraDeps, got %v", plain)
	}
}

// Bootstrap must store a guild the way the shared mapper does, so its agents
// and routes read back in spec order and the rows keep their full spec.
func TestBootstrap_Flow_KeepsSpecOrderAndSpecData(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	// IDs sort in the opposite order to the spec, so ID order can't pass.
	names := []string{"zulu", "mike", "alpha"}
	spec := &protocol.GuildSpec{
		ID:          "bootstrap-order-guild",
		Name:        "Bootstrap Order",
		Description: "Verifies bootstrap keeps spec order",
		Properties: map[string]interface{}{
			"messaging": map[string]interface{}{
				"backend_module": "rustic_ai.redis.messaging.backend",
				"backend_class":  "RedisMessagingBackend",
				"backend_config": map[string]interface{}{},
			},
		},
		Routes: &protocol.RoutingSlip{},
	}
	for _, name := range names {
		spec.Agents = append(spec.Agents, protocol.AgentSpec{
			ID:          name,
			Name:        name,
			Description: name,
			ClassName:   "rustic_ai.core.agents.testutils.echo_agent.EchoAgent",
		})
		spec.Routes.Steps = append(spec.Routes.Steps, protocol.RoutingRule{
			Agent:         &protocol.AgentTag{Name: strPtr(name)},
			Destination:   &protocol.RoutingDestination{Topics: protocol.TopicsFromSlice([]string{name + "-out"})},
			MarkForwarded: name == "mike",
		})
	}

	registerBootstrapAgentFixtures(t, db, spec)
	if _, err := Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-bootstrap", "user-bootstrap"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	model, err := db.GetGuild("bootstrap-order-guild")
	if err != nil {
		t.Fatalf("get guild: %v", err)
	}
	if len(model.SpecData) == 0 {
		t.Fatalf("guild row has no spec_data")
	}
	for i, agent := range model.Agents {
		if agent.Position != i || len(agent.SpecData) == 0 {
			t.Fatalf("agent %q: position %d, spec_data %q; want position %d with spec_data", agent.ID, agent.Position, agent.SpecData, i)
		}
	}
	for i, route := range model.Routes {
		if route.Position != i || len(route.SpecData) == 0 {
			t.Fatalf("route %q: position %d, spec_data %q; want position %d with spec_data", route.ID, route.Position, route.SpecData, i)
		}
	}

	stored := store.ToGuildSpec(model)
	for i, name := range names {
		if stored.Agents[i].Name != name {
			t.Fatalf("agent %d = %q, want %q", i, stored.Agents[i].Name, name)
		}
		step := stored.Routes.Steps[i]
		if *step.Agent.Name != name || step.MarkForwarded != (name == "mike") {
			t.Fatalf("route %d = %q (mark_forwarded %v), want %q", i, *step.Agent.Name, step.MarkForwarded, name)
		}
	}
}

// FORGE_STATIC_GUILD_ID replaces the spec's ID everywhere, so the stored guild
// and the spawned manager agree on it.
func TestBootstrap_Flow_StaticGuildIDOverridesSpecID(t *testing.T) {
	t.Setenv("FORGE_STATIC_GUILD_ID", "static-guild")
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	db, err := store.NewGormStore(store.DriverSQLite, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	defer func() { _ = db.Close() }()

	spec := &protocol.GuildSpec{
		ID:          "authored-id",
		Name:        "Static Guild",
		Description: "Verifies the static guild ID",
		Properties:  map[string]interface{}{},
		Agents: []protocol.AgentSpec{
			{Name: "Echo Agent", Description: "Echo", ClassName: "rustic_ai.core.agents.testutils.echo_agent.EchoAgent"},
		},
	}

	registerBootstrapAgentFixtures(t, db, spec)
	guildModel, err := Bootstrap(ctx, db, control.NewRedisControlTransport(rdb), nil, spec, "org-bootstrap", "user-bootstrap")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if guildModel.ID != "static-guild" {
		t.Fatalf("stored guild id = %q, want static-guild", guildModel.ID)
	}

	raw, err := rdb.RPop(ctx, "forge:control:requests").Result()
	if err != nil {
		t.Fatalf("pop control request: %v", err)
	}
	var wrapper struct {
		Payload protocol.SpawnRequest `json:"payload"`
	}
	if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
		t.Fatalf("decode control wrapper: %v", err)
	}
	if wrapper.Payload.GuildID != "static-guild" || wrapper.Payload.AgentSpec.ID != "static-guild#manager_agent" {
		t.Fatalf("spawned manager for guild %q as %q, want static-guild", wrapper.Payload.GuildID, wrapper.Payload.AgentSpec.ID)
	}

	agents, err := db.ListAgentsByGuild("static-guild")
	if err != nil || len(agents) != 1 || agents[0].ID != "static-guild#a-0" {
		t.Fatalf("stored agents = %+v (err %v), want static-guild#a-0", agents, err)
	}
}
