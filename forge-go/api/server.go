package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rustic-ai/forge/forge-go/api/contract"
	"github.com/rustic-ai/forge/forge-go/control"
	"github.com/rustic-ai/forge/forge-go/filesystem"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/gateway"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/infraevents"
	"github.com/rustic-ai/forge/forge-go/keychain"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/logstore"
	"github.com/rustic-ai/forge/forge-go/messaging"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/rustic-ai/forge/forge-go/secrets"
	"github.com/rustic-ai/forge/forge-go/supervisor"
)

type Server struct {
	// builtInNode is set when this server runs a built-in node (--with-client).
	builtInNode bool
	// leadership, when set, is the leader lease: endpoints that decide a placement go to the leader.
	leadership Leadership
	// serviceRestarts is the service restart loop's memory within a leader term.
	serviceRestarts serviceRestarts
	// serviceLocks serializes, per service, the stop or delete of a service
	// with the start of a guild bound to it (guild-dependencies.md, "Hosted
	// Forge").
	serviceLocks serviceLocks
	// decisions, when set, is the leader's reconciler: Relaunch and Retry decide from it.
	decisions LeaderDecisions
	// dependencyWrites runs an organization's dependency profile and
	// binding changes one at a time: each checks the others' results.
	dependencyWrites orgLocks
	store            store.Store
	statusStore      supervisor.AgentStatusStore
	controlPusher    protocol.ControlPusher
	msgClient        messaging.Backend
	infraPublisher   *infraevents.Publisher
	// launchPublisher sends the platform's typed protocol requests (retry, stop) to guild managers.
	launchPublisher *launchevents.Publisher
	fileStore       *filesystem.LocalFileStore
	localUI         *localUIState
	observeService  *observeService
	oauthManager    *oauth.Manager
	oauthTokens     *oauth.CachedTokenStore
	oauthClients    *oauth.CachedClientCredentialsStore
	// discoverLimits rate-limits provider URL checks per organization.
	discoverLimits     *orgRateLimiter
	secretManager      *secrets.Manager
	credentialRegistry *registry.Registry
	launchPreflights   *launchPreflightCache
	launchPreparations *launchPreparationStore
	preparationControl control.ControlPlane
	// liveRecords, when set, are the node records the agent log endpoint reads a running launch's
	// node from.
	liveRecords LiveRecords
	// logStore is the shared log store the nodes write and this server reads (WithAgentLog);
	// logStoreMismatches the nodes writing another store, logged once each.
	logStore           *logstore.Store
	logStoreMismatches sync.Map
	upgradePlanStore   *upgradePlanCache
	// upgradeOwner names this server when it claims a chat update.
	upgradeOwner string
	// upgradeTimings overrides defaultUpgradeTimings in tests.
	upgradeTimings *upgradeTimings
	// appStoreService is created on first use (see appStores).
	appStoreService    *appStoreService
	configurationError error
	// blueprintSpecs caches the agents of installed app versions'
	// blueprints (installSpecs), which don't change once installed.
	blueprintSpecs     sync.Map
	dataDir            string
	maxFileUploadBytes int64
	listenAddr         string
	server             *http.Server
}

func (s *Server) WithLaunchPreparationControl(controlPlane control.ControlPlane) *Server {
	s.preparationControl = controlPlane
	s.launchPreparations = newLaunchPreparationStore()
	return s
}

func NewServer(db store.Store, statusStore supervisor.AgentStatusStore, controlPusher protocol.ControlPusher, mc messaging.Backend, fs *filesystem.LocalFileStore, listenAddr string) *Server {
	var infraPublisher *infraevents.Publisher
	var launchPublisher *launchevents.Publisher
	if mc != nil {
		infraPublisher, _ = infraevents.NewPublisher(mc)
		launchPublisher, _ = launchevents.NewPublisher(mc)
	}
	identity, identityErr := loadLocalIdentityFromEnvironment()
	localUI := newLocalUIState(identity)
	s := &Server{
		store:              db,
		statusStore:        statusStore,
		controlPusher:      controlPusher,
		msgClient:          mc,
		infraPublisher:     infraPublisher,
		launchPublisher:    launchPublisher,
		fileStore:          fs,
		localUI:            localUI,
		configurationError: identityErr,
		dataDir:            forgepath.Resolve("data"),
		maxFileUploadBytes: filesystem.DefaultMaxFileUploadBytes,
		listenAddr:         listenAddr,
		discoverLimits:     newOrgRateLimiter(discoverLimitPerMinute, time.Minute),
	}
	return s
}

// WithMaxFileUploadBytes sets the per-file upload limit for all file routes.
func (s *Server) WithMaxFileUploadBytes(limit int64) *Server {
	s.maxFileUploadBytes = limit
	return s
}

// WithDataDir records the configured Forge data root used by embedded agent
// supervisors. Guild deletion uses the same root to remove Forge-owned agent
// runtime directories after workloads have stopped.
func (s *Server) WithDataDir(dataDir string) *Server {
	if value := strings.TrimSpace(dataDir); value != "" {
		s.dataDir = filepath.Clean(value)
	}
	return s
}

// ValidateConfiguration rejects incomplete local identity configuration before
// any HTTP listener or embedded client starts.
func (s *Server) ValidateConfiguration() error {
	if s.maxFileUploadBytes <= 0 {
		return fmt.Errorf("max-file-upload-bytes must be positive")
	}
	if envString("FORGE_IDENTITY_MODE", "local") == "local" && s.configurationError != nil {
		return fmt.Errorf("configure local identity: %w", s.configurationError)
	}
	return nil
}

// WithSecureStores initializes all managed credential persistence against the
// OS keychain. The supplied provider is used only for launch-time reads of
// organization-scoped storage keys; unscoped ambient names are never queried.
func (s *Server) WithSecureStores(provider *secrets.CachedProvider) error {
	cfg, err := oauth.LoadProvidersConfig(forgepath.OAuthProvidersConfigPath())
	if err != nil {
		return fmt.Errorf("load OAuth providers config: %w", err)
	}
	store := oauth.NewCachedTokenStore(oauth.NewKeychainTokenStore())
	credStore := oauth.NewCachedClientCredentialsStore(oauth.NewKeychainClientCredentialsStore())
	s.oauthTokens = store
	s.oauthClients = credStore
	// FORGE_OAUTH_CLIENT_NAME / FORGE_OAUTH_CLIENT_URI override the client_name
	// and client_uri registered with DCR providers; empty keeps the defaults
	// (name "Forge", uri omitted).
	// Stored providers come from Forge's database; their addresses may be
	// private ones only when FORGE_OAUTH_ALLOW_PRIVATE_ADDRESSES is on
	// (oauth-providers.md §3, "Addresses").
	opts := []oauth.ManagerOption{
		oauth.WithDynamicClient(os.Getenv("FORGE_OAUTH_CLIENT_NAME"), os.Getenv("FORGE_OAUTH_CLIENT_URI")),
		oauth.WithAllowPrivateAddresses(oauth.AllowPrivateAddressesFromEnv()),
	}
	if s.store != nil {
		opts = append(opts, oauth.WithProviderStore(oauthProviderSource{db: s.store}))
	}
	s.oauthManager = oauth.NewManagerWithStores(cfg, store, credStore, opts...)
	credentialRegistry, err := registry.Load("", s.oauthManager)
	if err != nil {
		return fmt.Errorf("load credential declarations from agent registry: %w", err)
	}
	profiles, err := allStoredProfiles(s.store)
	if err != nil {
		return err
	}
	// Labels are checked per organization, and a clash no longer stops Forge
	// (profile-schema.md, "Labels at startup"): an agent whose own
	// requirements merge two labels is refused when it is resolved.
	for orgID, err := range validateCredentialCatalogByOrg(credentialRegistry, profiles) {
		slog.Warn("an organization's credential labels clash; launches that need both are refused", "org_id", orgID, "error", err)
	}
	// A profile whose requirements name an unknown provider or an
	// undeclared scope no longer stops Forge (oauth-providers.md §4): it is
	// logged, and the profile's launches are refused at preflight, naming
	// the provider.
	for key, profile := range profiles {
		orgID, profileID, _ := strings.Cut(key, "/")
		if err := s.activateProfileOAuth(orgID, profileID, profile.Requirements); err != nil {
			slog.Warn("a dependency profile's OAuth requirements name a provider or scope that isn't configured; its launches are refused",
				"org_id", orgID, "profile", profileID, "error", err)
		}
	}
	// The other versions a profile may be bound to bring their own
	// (implementation-version-per-launch.md).
	s.activateAllVersionsOAuth()
	s.credentialRegistry = credentialRegistry
	keychain.SetOAuthManager(s.oauthManager)
	secretStore := secrets.NewKeychainSecretStore()
	metadata, ok := s.store.(secrets.MetadataIndex)
	if !ok {
		return fmt.Errorf("metastore does not support secret metadata")
	}
	s.secretManager = secrets.NewManagerWithMetadata(secretStore, metadata, provider)
	return nil
}

// ResolveAgentCredentialRequirements recomputes the exact Forge-owned
// credential declaration for one persisted agent. The result is carried only
// in the internal spawn envelope and is never written into AgentSpec.
func (s *Server) ResolveAgentCredentialRequirements(agent *protocol.AgentSpec, guildMap map[string]protocol.DependencySpec, dependencyProfiles []string, orgID string) (protocol.CredentialRequirements, error) {
	if s.credentialRegistry == nil {
		return protocol.CredentialRequirements{}, fmt.Errorf("credential registry is not configured")
	}
	return ResolveAgentCredentialRequirements(agent, guildMap, dependencyProfiles, s.credentialRegistry, s.store, orgID)
}

// activateProfileOAuth lets the OAuth manager request the scopes an
// organization's profile's requirements name: a host provider is activated,
// and one of the organization's stored providers, always active, is checked.
func (s *Server) activateProfileOAuth(orgID, profileID string, requirements protocol.CredentialRequirements) error {
	if s.oauthManager == nil {
		return nil
	}
	// Every need is tried, so one bad need never leaves another's provider
	// inactive.
	var errs []error
	for _, requirement := range requirements.OAuth {
		if err := s.oauthManager.ActivateProviderRequirements(orgID, requirement.Provider, requirement.Scopes); err != nil {
			errs = append(errs, fmt.Errorf("dependency profile %q OAuth requirements: %w", profileID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) ClearSecureCaches() {
	if s.oauthTokens != nil {
		s.oauthTokens.Clear()
	}
	if s.oauthClients != nil {
		s.oauthClients.Clear()
	}
	keychain.SetOAuthManager(nil)
}

// OAuthManager returns the manager initialized by WithSecureStores.
func (s *Server) OAuthManager() *oauth.Manager {
	return s.oauthManager
}

// SecretManager returns the manager initialized by WithSecureStores.
func (s *Server) SecretManager() *secrets.Manager {
	return s.secretManager
}

// ReadyDependencyProfiles evaluates the embedded node against the value-free
// local secret metadata index, avoiding keychain reads during registration.
// Profiles live in the store, so the embedded node can run any of them.
func (s *Server) ReadyDependencyProfiles() ([]string, error) {
	if err := s.ValidateConfiguration(); err != nil {
		return nil, err
	}
	return []string{AllDependencyProfiles}, nil
}

func (s *Server) WithObservability(mode, sqliteDBPath string) *Server {
	s.observeService = newObserveService(mode, sqliteDBPath)
	return s
}

func (s *Server) Start(ctx context.Context) error {
	if err := s.ValidateConfiguration(); err != nil {
		return err
	}
	gin.SetMode(gin.ReleaseMode)
	router := s.buildRouter()

	s.server = &http.Server{
		Addr:    s.listenAddr,
		Handler: WithLogging(WithRecovery(WithCORS(WithJSONResponse(WithTelemetry("forge.http", WithLeaderForwarding(s.leadership, router)))))),
	}

	// Settle chat updates a stopped server left half done.
	if s.store != nil {
		// Bindings recorded before the table existed go into it first: the
		// loops below read them.
		s.backfillGuildBindings()
		s.StartAppUpgradeRecovery(ctx)
		s.StartServiceRestarts(ctx)
		s.StartDownServiceAnswers(ctx)
		s.StartAppStoreRefresh(ctx)
		s.StartImplementationVersionChecks(ctx)
		s.StartDependencyIntegrityCheck(ctx)
	}
	s.StartLogStoreSweep(ctx)

	errChan := make(chan error, 1)
	go func() {
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()

	select {
	case <-ctx.Done():
		return s.server.Shutdown(context.Background())
	case err := <-errChan:
		return fmt.Errorf("http server error: %w", err)
	}
}

func (s *Server) buildRouter() *gin.Engine {
	router := gin.New()
	router.RedirectTrailingSlash = true
	router.GET("/ping", s.Healthz)
	router.DELETE("/nodes/:node_id", wrapHTTPWithPathValues(NodeDeregisterHandler, "node_id"))

	router.POST("/manager/guilds/ensure", wrapHTTPWithPathValues(s.HandleManagerEnsureGuild))
	router.GET("/manager/guilds/:guild_id/spec", wrapHTTPWithPathValues(s.HandleManagerGetGuildSpec, "guild_id"))
	router.PATCH("/manager/guilds/:guild_id/status", wrapHTTPWithPathValues(s.HandleManagerUpdateGuildStatus, "guild_id"))
	router.POST("/manager/guilds/:guild_id/agents/ensure", wrapHTTPWithPathValues(s.HandleManagerEnsureAgent, "guild_id"))
	router.PATCH(
		"/manager/guilds/:guild_id/agents/:agent_id/status",
		wrapHTTPWithPathValues(s.HandleManagerUpdateAgentStatus, "guild_id", "agent_id"),
	)
	router.POST("/manager/guilds/:guild_id/routes", wrapHTTPWithPathValues(s.HandleManagerAddRoutingRule, "guild_id"))
	router.DELETE(
		"/manager/guilds/:guild_id/routes/:rule_hashid",
		wrapHTTPWithPathValues(s.HandleManagerRemoveRoutingRule, "guild_id", "rule_hashid"),
	)
	router.POST(
		"/manager/guilds/:guild_id/lifecycle/heartbeat",
		wrapHTTPWithPathValues(s.HandleManagerProcessHeartbeat, "guild_id"),
	)

	enablePublic := envBool("FORGE_ENABLE_PUBLIC_API", true)
	enableUI := envBool("FORGE_ENABLE_UI_API", true)
	identityMode := envString("FORGE_IDENTITY_MODE", "local")
	quotaMode := envString("FORGE_QUOTA_MODE", "local")

	// WebSocket endpoints remain manual and use a path-value adapter.
	gemGen, _ := protocol.NewGemstoneGenerator(1)
	if enablePublic {
		router.GET("/catalog/blueprints/:blueprint_id/dependencies", wrapHTTPWithPathValues(handleGetBlueprintDependencies(s.store), "blueprint_id"))
		router.GET("/dependencies", wrapHTTP(handleListConfiguredDependencies(s.store, s.dependencyOrgID)))
		router.GET("/dependencies/provided-type/:provided_type", wrapHTTPWithPathValues(handleListConfiguredDependencies(s.store, s.dependencyOrgID), "provided_type"))
		router.GET("/catalog/agents/:class_name/dependencies", wrapHTTPWithPathValues(handleGetCatalogAgentDependenciesByClassName(s.store), "class_name"))
		router.GET("/ws/guilds/:id/usercomms/:user_id/:user_name", wrapHTTPWithPathValues(s.guildRoute(PermissionGuildOpen, "id", s.onlyTheCaller(gateway.UserCommsHandler(s.msgClient, s.store, gemGen))), "id", "user_id", "user_name"))
		router.GET("/ws/guilds/:id/syscomms/:user_id", wrapHTTPWithPathValues(s.guildRoute(PermissionGuildOpen, "id", s.onlyTheCaller(gateway.SysCommsHandler(s.msgClient, s.store, gemGen))), "id", "user_id"))

		// Contract-first REST surface. Secrets and OAuth are part of this
		// generated surface too; their handlers guard on the relevant manager
		// being configured and return 404 when it is not.
		contract.RegisterHandlersWithOptions(router, s, contract.GinServerOptions{
			ErrorHandler: func(c *gin.Context, err error, statusCode int) {
				ReplyError(c.Writer, statusCode, err.Error())
			},
		})
	}

	if enablePublic && identityMode == "local" {
		s.registerLocalIdentityRoutes(router)
	}
	if enablePublic && quotaMode == "local" {
		s.registerLocalQuotaRoutes(router)
	}
	if enableUI {
		s.registerRusticUIRoutes(router, gemGen)
		router.GET("/rustic/observe/guilds/:guild_id/messages/:msg_id/spans", wrapHTTPWithPathValues(s.guildRoute(PermissionGuildOpen, "guild_id", s.handleObserveMessageSpans()), "guild_id", "msg_id"))
		router.GET("/rustic/catalog/blueprints/:blueprint_id/dependencies", wrapHTTPWithPathValues(handleGetBlueprintDependencies(s.store), "blueprint_id"))
		router.GET("/rustic/dependencies", wrapHTTP(handleListConfiguredDependencies(s.store, s.dependencyOrgID)))
		router.GET("/rustic/dependencies/provided-type/:provided_type", wrapHTTPWithPathValues(handleListConfiguredDependencies(s.store, s.dependencyOrgID), "provided_type"))
		router.GET("/rustic/catalog/agents/:class_name/dependencies", wrapHTTPWithPathValues(handleGetCatalogAgentDependenciesByClassName(s.store), "class_name"))
		contract.RegisterHandlersWithOptions(router, s, contract.GinServerOptions{
			BaseURL: "/rustic",
			ErrorHandler: func(c *gin.Context, err error, statusCode int) {
				ReplyError(c.Writer, statusCode, err.Error())
			},
		})
	}
	return router
}

func wrapHTTPWithPathValues(handler http.HandlerFunc, params ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, p := range params {
			c.Request.SetPathValue(p, c.Param(p))
		}
		handler(c.Writer, c.Request)
	}
}

func wrapHTTP(handler http.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		handler(c.Writer, c.Request)
	}
}

func envBool(name string, defaultVal bool) bool {
	v, ok := os.LookupEnv(name)
	if !ok {
		return defaultVal
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "y", "on":
		return true
	case "0", "false", "no", "n", "off":
		return false
	default:
		return defaultVal
	}
}

func envString(name, defaultVal string) string {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return defaultVal
	}
	return strings.ToLower(v)
}
