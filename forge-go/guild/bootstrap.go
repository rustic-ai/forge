package guild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rustic-ai/forge/forge-go/applayers"
	"os"
	"path/filepath"
	"strings"

	"log/slog"

	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"gopkg.in/yaml.v3"
)

func Bootstrap(ctx context.Context, db store.Store, pusher protocol.ControlPusher, infraPublisher *infraevents.Publisher, spec *protocol.GuildSpec, orgID, createdBy, dependencyConfigPath string) (*store.GuildModel, error) {
	return bootstrap(ctx, db, pusher, infraPublisher, spec, orgID, createdBy, dependencyConfigPath, nil)
}

func BootstrapWithDependencyProfiles(ctx context.Context, db store.Store, pusher protocol.ControlPusher, infraPublisher *infraevents.Publisher, spec *protocol.GuildSpec, orgID, createdBy, dependencyConfigPath string, dependencyProfiles map[string][]string) (*store.GuildModel, error) {
	return bootstrap(ctx, db, pusher, infraPublisher, spec, orgID, createdBy, dependencyConfigPath, dependencyProfiles)
}

func bootstrap(ctx context.Context, db store.Store, pusher protocol.ControlPusher, infraPublisher *infraevents.Publisher, spec *protocol.GuildSpec, orgID, createdBy, dependencyConfigPath string, dependencyProfiles map[string][]string) (*store.GuildModel, error) {
	guildModel, agentModels, err := BuildGuildModels(spec, db, orgID, createdBy, dependencyConfigPath, dependencyProfiles)
	if err != nil {
		return nil, err
	}
	if err := db.CreateGuildWithAgents(guildModel, agentModels); err != nil {
		return nil, fmt.Errorf("failed to persist guild and agents: %w", err)
	}

	_ = infraPublisher.Emit(ctx, infraevents.EmitParams{
		Kind:            "guild.launch.persisted",
		Severity:        infraevents.SeverityInfo,
		GuildID:         guildModel.ID,
		OrganizationID:  orgID,
		SourceComponent: "forge-go.guild-bootstrap",
		Message:         "guild metadata persisted",
	})

	if err := EnqueueGuildManagerSpawn(ctx, pusher, infraPublisher, spec, orgID, createdBy); err != nil {
		return nil, fmt.Errorf("failed to enqueue GMA spawn request: %w", err)
	}

	slog.Info("Guild bootstrap complete. Enqueued GuildManagerAgent.", "guild_id", guildModel.ID)

	return guildModel, nil
}

// BuildGuildModels finishes a guild spec (defaults, dependencies, state
// manager) and builds the rows bootstrap stores, without storing anything.
// App updates use it to build a chat's new rows.
func BuildGuildModels(spec *protocol.GuildSpec, db store.Store, orgID, createdBy, dependencyConfigPath string, dependencyProfiles map[string][]string) (*store.GuildModel, []store.AgentModel, error) {
	// Settle the guild ID first: defaults and the stored rows are named after it.
	spec.ID = resolveGuildID(spec)
	applyDefaults(spec)

	// Dependency files are installation catalogs. Only materialize profiles
	// required by this guild; explicit spec-level dependencies remain authoritative.
	forgeHomeDeps := forgepath.Resolve(forgepath.DependencyConfigFile)
	if err := mergeRequiredDependencies(spec, db, append([]string{forgeHomeDeps, dependencyConfigPath}, appProfilePaths(spec.App())...)...); err != nil {
		return nil, nil, fmt.Errorf("failed to materialize dependencies: %w", err)
	}
	stripDependencyCatalogMetadata(spec)
	if err := ApplyFilesystemGlobalRoot(spec, strings.TrimSpace(os.Getenv(forgeFilesystemGlobalRootEnv))); err != nil {
		return nil, nil, fmt.Errorf("failed to normalize filesystem dependency: %w", err)
	}

	// Finish the spec before storing it: the stored rows keep a copy of it.
	if err := ValidateID(spec.ID); err != nil {
		return nil, nil, err
	}
	normalizeRuntimeSpecIDs(spec, spec.ID)
	applyStateManagerConfig(spec, orgID, spec.ID)

	guildModel, agentModels := buildModelsWithDependencyProfiles(spec, orgID, createdBy, dependencyProfiles)
	recordAppRoutes(guildModel)
	return guildModel, agentModels, nil
}

func EnqueueGuildManagerSpawn(ctx context.Context, pusher protocol.ControlPusher, infraPublisher *infraevents.Publisher, spec *protocol.GuildSpec, orgID, createdBy string) error {
	_, err := EnqueueGuildManagerLaunch(ctx, pusher, infraPublisher, spec, orgID, createdBy)
	return err
}

// EnqueueGuildManagerLaunch enqueues a new launch of the guild's manager and returns its launch
// id, which the manager's status and a failure of this launch carry.
func EnqueueGuildManagerLaunch(ctx context.Context, pusher protocol.ControlPusher, infraPublisher *infraevents.Publisher, spec *protocol.GuildSpec, orgID, createdBy string) (string, error) {
	if spec == nil {
		return "", fmt.Errorf("guild spec is required")
	}
	if spec.ID == "" {
		return "", fmt.Errorf("guild spec id is required")
	}
	if strings.TrimSpace(createdBy) == "" {
		return "", fmt.Errorf("guild creator is required")
	}
	normalizeRuntimeSpecIDs(spec, spec.ID)

	spawnReq, err := BuildGuildManagerSpawnRequest(spec, orgID, createdBy)
	if err != nil {
		return "", err
	}

	_ = infraPublisher.Emit(ctx, infraevents.EmitParams{
		Kind:            "guild.launch.enqueue_requested",
		Severity:        infraevents.SeverityInfo,
		GuildID:         spec.ID,
		OrganizationID:  orgID,
		AgentID:         spawnReq.AgentSpec.ID,
		RequestID:       spawnReq.RequestID,
		SourceComponent: "forge-go.guild-bootstrap",
		Message:         "guild manager spawn enqueue requested",
	})

	if err := protocol.PushSpawnRequest(ctx, pusher, spawnReq); err != nil {
		_ = infraPublisher.Emit(ctx, infraevents.EmitParams{
			Kind:            "guild.launch.enqueue_failed",
			Severity:        infraevents.SeverityError,
			GuildID:         spec.ID,
			OrganizationID:  orgID,
			AgentID:         spawnReq.AgentSpec.ID,
			RequestID:       spawnReq.RequestID,
			SourceComponent: "forge-go.guild-bootstrap",
			Message:         "guild manager spawn enqueue failed",
			Detail: map[string]any{
				"error": err.Error(),
			},
		})
		return "", err
	}

	_ = infraPublisher.Emit(ctx, infraevents.EmitParams{
		Kind:            "guild.launch.enqueued",
		Severity:        infraevents.SeverityInfo,
		GuildID:         spec.ID,
		OrganizationID:  orgID,
		AgentID:         spawnReq.AgentSpec.ID,
		RequestID:       spawnReq.RequestID,
		SourceComponent: "forge-go.guild-bootstrap",
		Message:         "guild manager spawn enqueued",
	})

	return spawnReq.LaunchID, nil
}

// BuildGuildManagerSpawnRequest builds the spawn request of one launch of the guild's manager.
// The manager carries no copy of the guild spec: it is part of its guild, so a copy would be fed
// back into every agent's spec, and the manager reads the spec from the store. Each call mints a
// new launch id and a request id of its own.
func BuildGuildManagerSpawnRequest(spec *protocol.GuildSpec, orgID, createdBy string) (protocol.SpawnRequest, error) {
	if spec == nil || spec.ID == "" {
		return protocol.SpawnRequest{}, fmt.Errorf("guild spec with id is required")
	}
	managerID := spec.ID + "#manager_agent"
	managerAPIBaseURL := strings.TrimSpace(os.Getenv("FORGE_MANAGER_API_BASE_URL"))
	if managerAPIBaseURL == "" {
		managerAPIBaseURL = "http://127.0.0.1:9090"
	}
	managerAPIToken := strings.TrimSpace(os.Getenv("FORGE_MANAGER_API_TOKEN"))
	launchID := launchevents.NewLaunchID()

	return protocol.SpawnRequest{
		RequestID: "launch-" + spec.ID + "-" + launchID,
		LaunchID:  launchID,
		GuildID:   spec.ID,
		AgentSpec: protocol.AgentSpec{
			ID:          managerID,
			Name:        spec.Name + " Manager",
			Description: "System agent for guild lifecycle orchestration",
			ClassName:   GuildManagerClassName,
			AdditionalTopics: []string{
				"system_topic",
				"heartbeat_topic",
				"guild_status_topic",
				// Runtimes publish every agent's launch events here; the manager records them.
				launchevents.Topic,
			},
			ListenToDefaultTopic: boolPtr(false),
			Properties: map[string]interface{}{
				"manager_api_base_url": managerAPIBaseURL,
				"organization_id":      orgID,
				"created_by":           createdBy,
				"manager_api_token":    managerAPIToken,
			},
		},
		ClientType: "forge",
		ClientProperties: protocol.JSONB{
			"manager_api_base_url": managerAPIBaseURL,
			"organization_id":      orgID,
			"created_by":           createdBy,
		},
	}, nil
}

func normalizeRuntimeSpecIDs(spec *protocol.GuildSpec, guildID string) {
	if spec.ID == "" {
		spec.ID = guildID
	}
	for i := range spec.Agents {
		defaultID := fmt.Sprintf("a-%d", i)
		if spec.Agents[i].ID == "" || spec.Agents[i].ID == defaultID {
			spec.Agents[i].ID = fmt.Sprintf("%s#a-%d", guildID, i)
		}
	}
}

func applyDefaults(spec *protocol.GuildSpec) {
	if spec.Properties == nil {
		spec.Properties = make(map[string]interface{})
	}
	for i := range spec.Agents {
		if spec.Agents[i].ID == "" {
			if spec.ID != "" {
				spec.Agents[i].ID = fmt.Sprintf("%s#a-%d", spec.ID, i)
			} else {
				spec.Agents[i].ID = fmt.Sprintf("a-%d", i)
			}
		}
		if spec.Agents[i].Properties == nil {
			spec.Agents[i].Properties = map[string]interface{}{}
		}
		if spec.Agents[i].AdditionalTopics == nil {
			spec.Agents[i].AdditionalTopics = []string{}
		}
		if spec.Agents[i].AdditionalDependencies == nil {
			spec.Agents[i].AdditionalDependencies = []string{}
		}
		if spec.Agents[i].DependencyMap == nil {
			spec.Agents[i].DependencyMap = map[string]protocol.DependencySpec{}
		}
		if spec.Agents[i].Predicates == nil {
			spec.Agents[i].Predicates = map[string]protocol.RuntimePredicate{}
		}
	}

	// Execution engine default (env var override supported)
	if spec.Properties["execution_engine"] == nil {
		ee := os.Getenv("RUSTIC_AI_EXECUTION_ENGINE")
		if ee == "" {
			ee = "rustic_ai.forge.execution_engine.ForgeExecutionEngine"
		}
		spec.Properties["execution_engine"] = ee
	}

	// Messaging default (env var overrides supported)
	if spec.Properties["messaging"] == nil {
		backendModule := os.Getenv("RUSTIC_AI_MESSAGING_MODULE")
		if backendModule == "" {
			backendModule = "rustic_ai.redis.messaging.backend"
		}
		backendClass := os.Getenv("RUSTIC_AI_MESSAGING_CLASS")
		if backendClass == "" {
			backendClass = "RedisMessagingBackend"
		}
		var backendConfig map[string]interface{}
		if raw := os.Getenv("RUSTIC_AI_MESSAGING_BACKEND_CONFIG"); raw != "" {
			_ = json.Unmarshal([]byte(raw), &backendConfig)
		}
		if backendConfig == nil {
			if backendClass == "NATSMessagingBackend" {
				backendConfig = map[string]interface{}{}
			} else {
				redisHost := os.Getenv("REDIS_HOST")
				if redisHost == "" {
					redisHost = "localhost"
				}
				redisPort := os.Getenv("REDIS_PORT")
				if redisPort == "" {
					redisPort = "6379"
				}
				backendConfig = map[string]interface{}{
					"redis_client": map[string]interface{}{
						"host": redisHost,
						"port": redisPort,
						"db":   0,
					},
				}
			}
		}
		spec.Properties["messaging"] = map[string]interface{}{
			"backend_module": backendModule,
			"backend_class":  backendClass,
			"backend_config": backendConfig,
		}
	}

	applyStateManagerDefault(spec)
}

// applyStateManagerDefault sets the state manager from RUSTIC_AI_STATE_MANAGER
// when the spec doesn't name one.
func applyStateManagerDefault(spec *protocol.GuildSpec) {
	if spec.Properties == nil {
		spec.Properties = make(map[string]interface{})
	}
	if spec.Properties["state_manager"] == nil {
		if sm := os.Getenv("RUSTIC_AI_STATE_MANAGER"); sm != "" {
			spec.Properties["state_manager"] = sm
		}
	}
}

// ApplyStateManagerDefaults gives a stored guild the state manager defaults a
// new guild gets at bootstrap. A guild stored before a default was configured
// has none, and its manager would otherwise read the state manager from the
// environment without the configuration it needs.
func ApplyStateManagerDefaults(spec *protocol.GuildSpec, orgID string) {
	applyStateManagerDefault(spec)
	applyStateManagerConfig(spec, orgID, spec.ID)
}

// BuildPersistedGuildManagerSpawnRequest builds the Guild Manager's spawn
// request from the stored guild. Every manager spawn is dispatched this way,
// so a stored guild that predates a state manager default gets it here.
func BuildPersistedGuildManagerSpawnRequest(model *store.GuildModel) (protocol.SpawnRequest, error) {
	spec := store.ToGuildSpec(model)
	ApplyStateManagerDefaults(spec, model.OrganizationID)
	return BuildGuildManagerSpawnRequest(spec, model.OrganizationID, model.CreatedBy)
}

func applyStateManagerConfig(spec *protocol.GuildSpec, orgID, guildID string) {
	sm, _ := spec.Properties["state_manager"].(string)
	if !strings.Contains(sm, "DiskCacheStateManager") {
		return
	}
	if spec.Properties["state_manager_config"] != nil {
		return
	}
	cacheDir := filepath.Join(forgepath.ForgeHome(), "state_stores", orgID, guildID)
	spec.Properties["state_manager_config"] = map[string]interface{}{
		"cache_dir": cacheDir,
	}
}

func mergeDependencies(spec *protocol.GuildSpec, configPath string) error {
	fileData, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read dependency config: %w", err)
	}

	var fileDeps map[string]protocol.DependencySpec
	if err := yaml.Unmarshal(fileData, &fileDeps); err != nil {
		return fmt.Errorf("parse dependency config: %w", err)
	}

	if spec.DependencyMap == nil {
		spec.DependencyMap = make(map[string]protocol.DependencySpec)
	}

	for key, fileDef := range fileDeps {
		if _, exists := spec.DependencyMap[key]; !exists {
			spec.DependencyMap[key] = fileDef
		}
	}

	return nil
}

// AppRecordKey is the guild property that records the installed app version
// a guild runs and the agents and routes that version created.
const AppRecordKey = "forge_app"

// AppRefForAgent returns the installed app version a guild's app record
// pins an agent to, or nil when the agent isn't one of the app's.
func AppRefForAgent(properties map[string]interface{}, agentID string) *protocol.AppRef {
	record, ok := properties[AppRecordKey].(map[string]interface{})
	if !ok {
		return nil
	}
	appID, _ := record["id"].(string)
	version, _ := record["version"].(string)
	agents, _ := record["agents"].(map[string]interface{})
	if appID == "" || version == "" {
		return nil
	}
	for _, id := range agents {
		if id == agentID {
			return &protocol.AppRef{ID: appID, Version: version}
		}
	}
	return nil
}

// recordAppRoutes gives the guild's routes their ids before they are stored
// and lists them in the guild's app record, so an update can tell the app's
// routes from routes added later.
func recordAppRoutes(model *store.GuildModel) {
	for i := range model.Routes {
		if model.Routes[i].ID == "" {
			model.Routes[i].ID = idgen.NewShortUUID()
		}
	}
	record, ok := model.Properties[AppRecordKey].(map[string]interface{})
	if !ok {
		return
	}
	// Every route of a guild being built comes from its app's blueprint.
	ids := make([]interface{}, 0, len(model.Routes))
	for i := range model.Routes {
		ids = append(ids, model.Routes[i].ID)
	}
	record["routes"] = ids
}

// appProfilePaths returns the dependency profiles of installed apps as the
// given app version sees them (nil: every installed app). They come after the
// host files, so host and user profiles always win.
func appProfilePaths(app *protocol.AppRef) []string {
	var files []applayers.LayerFile
	if app != nil {
		files = applayers.FilesFor(applayers.ProfilesFile, app.ID, app.Version)
	} else {
		files = applayers.Files(applayers.ProfilesFile)
	}
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	return paths
}

func mergeRequiredDependencies(spec *protocol.GuildSpec, db store.Store, configPaths ...string) error {
	candidates := map[string]protocol.DependencySpec{}
	// Later paths have lower priority.
	for index := len(configPaths) - 1; index >= 0; index-- {
		data, err := os.ReadFile(configPaths[index])
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		parsed := map[string]protocol.DependencySpec{}
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			return err
		}
		for key, dependency := range parsed {
			candidates[key] = dependency
		}
	}

	// Conventional default keys remain the compatibility fallback for specs
	// created before agent dependency metadata was authoritative.
	required := map[string]bool{"filesystem": true, "llm": true}
	for _, agent := range spec.Agents {
		for _, key := range agent.AdditionalDependencies {
			required[strings.SplitN(key, ":", 2)[0]] = true
		}
		entry, err := db.GetAgentByClassName(agent.ClassName)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf(
					"agent %q uses unregistered class %q; cannot determine required dependencies",
					agent.ID,
					agent.ClassName,
				)
			}
			return fmt.Errorf(
				"look up dependency metadata for agent %q class %q: %w",
				agent.ID,
				agent.ClassName,
				err,
			)
		}
		for key := range entry.AgentDependencies {
			if _, explicitlyBound := agent.DependencyMap[key]; !explicitlyBound {
				required[key] = true
			}
		}
	}
	if spec.DependencyMap == nil {
		spec.DependencyMap = map[string]protocol.DependencySpec{}
	}
	for key := range required {
		if _, exists := spec.DependencyMap[key]; exists {
			continue
		}
		if dependency, exists := candidates[key]; exists {
			spec.DependencyMap[key] = dependency
		}
	}
	return nil
}

func stripDependencyCatalogMetadata(spec *protocol.GuildSpec) {
	for key, dependency := range spec.DependencyMap {
		dependency.ProvidedType = ""
		spec.DependencyMap[key] = dependency
	}
	for agentIndex := range spec.Agents {
		for key, dependency := range spec.Agents[agentIndex].DependencyMap {
			dependency.ProvidedType = ""
			spec.Agents[agentIndex].DependencyMap[key] = dependency
		}
	}
}

// resolveGuildID returns the ID a new guild is stored under:
// FORGE_STATIC_GUILD_ID when set, then the spec's own ID, then a new one.
func resolveGuildID(spec *protocol.GuildSpec) string {
	if id := os.Getenv("FORGE_STATIC_GUILD_ID"); id != "" {
		return id
	}
	if spec.ID != "" {
		return spec.ID
	}
	return idgen.NewShortUUID()
}

// buildModels converts a finished spec into its guild row and agent rows.
// It uses the store's mapper, as every other path that saves a guild does,
// so the rows keep the spec's order and full spec data.
func buildModels(spec *protocol.GuildSpec, orgID, createdBy string) (*store.GuildModel, []store.AgentModel) {
	return buildModelsWithDependencyProfiles(spec, orgID, createdBy, nil)
}

// buildModelsWithDependencyProfiles is buildModels that also records, per agent, the dependency profiles chosen
// at launch. They are Forge's placement metadata and are kept beside the agent's spec, not inside it.
func buildModelsWithDependencyProfiles(spec *protocol.GuildSpec, orgID, createdBy string, dependencyProfiles map[string][]string) (*store.GuildModel, []store.AgentModel) {
	gm := store.FromGuildSpec(spec, orgID, createdBy)
	gm.Status = store.GuildStatusRequested
	// CreateGuildWithAgents saves the guild's routes with it, and its agents
	// separately.
	agents := gm.Agents
	gm.Agents = nil
	for i := range agents {
		agents[i].DependencyProfiles = append(store.JSONBStringList(nil), dependencyProfiles[agents[i].ID]...)
	}
	return gm, agents
}
