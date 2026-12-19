package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/launchevents"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

type LaunchRequirementAction struct {
	Kind                      string `json:"kind"`
	Method                    string `json:"method"`
	Href                      string `json:"href"`
	RequiresClientCredentials bool   `json:"requires_client_credentials,omitempty"`
	// RequiresClientSecret is set on an OAuth action: true when the caller
	// must send a client secret, because the provider has no client of its
	// own from DCR and doesn't use PKCE (oauth-providers.md §2). Absent from
	// an older Forge and from other actions.
	RequiresClientSecret *bool `json:"requires_client_secret,omitempty"`
	// Permission is the permission the action needs, when it needs one: an
	// organization sign-in's connect needs org.integrations.manage. A caller
	// without it is shown that an admin must connect it.
	Permission Permission `json:"permission,omitempty"`
	// Body is what the action sends: the agreement an effect's Allow
	// records.
	Body *EffectAgreementRequest `json:"body,omitempty"`
}

type LaunchRequirement struct {
	ID            string                        `json:"id"`
	Kind          string                        `json:"kind"`
	Label         string                        `json:"label"`
	Optional      bool                          `json:"optional"`
	Status        string                        `json:"status"`
	Scopes        []string                      `json:"scopes,omitempty"`
	MissingScopes []string                      `json:"missing_scopes,omitempty"`
	Sources       []CredentialRequirementSource `json:"sources"`
	Action        *LaunchRequirementAction      `json:"action,omitempty"`
	// Actions lists every action that resolves the requirement, Action
	// first: an effect's Allow, then Change profile when a profile causes it.
	Actions []LaunchRequirementAction `json:"actions,omitempty"`
	// Reason says why an effect requirement isn't met: effect_not_agreed,
	// effect_unavailable_here, effect_check_failed or unknown_resolver.
	Reason string `json:"reason,omitempty"`
	// Effect describes the effect of an "effect" requirement.
	Effect *LaunchEffect `json:"effect,omitempty"`
	// Dependency describes the need of a "dependency" requirement: a need
	// no launch, app or organization binding covers.
	Dependency *LaunchDependencyNeed `json:"dependency,omitempty"`
	// Detail says why a sign-in is unavailable, when Forge can say: a
	// per-person sign-in a launch no one started can't use.
	Detail string `json:"detail,omitempty"`
	// AppDependency describes an "app_dependency" requirement: a required
	// service the launch has none it can use of (guild-dependencies.md).
	AppDependency *LaunchAppDependency `json:"app_dependency,omitempty"`
	// ForService marks a requirement of a required service's own start,
	// shown with the launch that needs the service.
	ForService *LaunchForService `json:"for_service,omitempty"`
	secretKey  string
	provider   string
}

// LaunchDependencyNeed is a need a launch can't bind: what a profile must
// provide and who needs it.
type LaunchDependencyNeed struct {
	Key          string   `json:"key"`
	ProvidedType string   `json:"provided_type,omitempty"`
	Scopes       []string `json:"scopes"`
	// Capabilities are what the bound profile must be able to do (a model
	// that calls tools); a profile lacking one doesn't satisfy the need.
	Capabilities []string `json:"capabilities"`
	// Shared needs are bound once, for the app or the organization, never
	// chosen at launch: those used at guild or org scope, and those a
	// resolver injects.
	Shared     bool     `json:"shared"`
	AgentIDs   []string `json:"agent_ids"`
	AgentNames []string `json:"agent_names"`
	// AppID is the app whose launch needs it; an app binding remembers the
	// choice for that app.
	AppID string `json:"app_id,omitempty"`
	// PreferredImplementation is the app's hint, offered first.
	PreferredImplementation string `json:"preferred_implementation,omitempty"`
	// Via lists the profiles whose implementations need it, beside the
	// agents; ViaNames are their display names. One binding serves all.
	Via      []string `json:"via"`
	ViaNames []string `json:"via_names"`
	// Reasons say why bindings that exist for the key don't satisfy it (the
	// profile provides another type or lacks a capability).
	Reasons []string `json:"reasons,omitempty"`
	// NoFittingVersion is present when the need is unbound because its
	// profile has no stored version that fits the agent's lock.
	NoFittingVersion *LaunchNoFittingVersion `json:"no_fitting_version,omitempty"`
	// Choices are what the need can be bound to, in the order to offer them
	// (dependency-defaults.md, "One answer from Forge"). Implementations an
	// app store offers and the organization hasn't added aren't among them.
	Choices []dependencies.Choice `json:"choices"`
}

// LaunchNoFittingVersion says which profile has no stored version that fits
// an app version's lock (implementation-version-per-launch.md, "No version
// fits").
type LaunchNoFittingVersion struct {
	ProfileID string `json:"profile_id"`
	// ProfileName is the profile's display name, else its id.
	ProfileName        string   `json:"profile_name"`
	ImplementationID   string   `json:"implementation_id"`
	SavedVersion       string   `json:"saved_version"`
	VersionsConsidered []string `json:"versions_considered"`
	// AppID and AppVersion are the app version whose lock no version fits.
	AppID      string `json:"app_id"`
	AppVersion string `json:"app_version"`
}

type LaunchPreflightResponse struct {
	ID           string              `json:"id"`
	Fingerprint  string              `json:"fingerprint"`
	Status       string              `json:"status"`
	Ready        bool                `json:"ready"`
	ExpiresAt    time.Time           `json:"expires_at"`
	Requirements []LaunchRequirement `json:"requirements"`
	// Profiles are the dependency profiles the launch binds its needs to,
	// whether chosen at launch, bound for the app or the organization's
	// defaults, so a host can prepare what they run on (a local model's
	// download, say) before the guild starts.
	Profiles []string `json:"profiles"`
}

func opaqueRequirementID(kind, identity string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + identity))
	return "req_" + hex.EncodeToString(sum[:12])
}

// evaluateRequirements checks a launch's requirements: its effects, its
// bindings and its credentials. Effects are evaluated directly after the
// catalog is loaded and before credentials (effect-consent.md, "When effects
// are evaluated"), for the owner ectx names. A failure to evaluate them is an
// EffectCheckError; when they block the launch, a later failure (a binding
// plan or credentials that can't be resolved) still returns the blocked
// response, so no other error skips them.
func (s *Server) evaluateRequirements(spec *protocol.GuildSpec, dependencyProfiles map[string][]string, orgID string, ectx effectContext) (LaunchPreflightResponse, error) {
	reg, err := s.agentRegistry()
	if err != nil {
		return LaunchPreflightResponse{}, &guild.EffectCheckError{Err: fmt.Errorf("load agent registry: %w", err)}
	}
	// One read of the organization's catalog serves the effects, the
	// bindings and the profiles' credentials.
	depCatalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		return LaunchPreflightResponse{}, &guild.EffectCheckError{Err: fmt.Errorf("load dependency profiles: %w", err)}
	}
	plan, planErr := guild.BindingPlanWith(depCatalog, spec, s.store, dependencyProfiles)
	if planErr != nil {
		plan = nil
	}
	effects, err := effectRequirementsWith(s.store, reg, s.Deployment(), depCatalog, plan, spec, dependencyProfiles, nil, orgID, ectx)
	if err != nil {
		return LaunchPreflightResponse{}, err
	}
	blockOnEffects := func(err error) (LaunchPreflightResponse, error) {
		if len(unmetEffects(effects)) > 0 {
			return effectsBlockedResponse(effects, spec, orgID), nil
		}
		return LaunchPreflightResponse{}, err
	}
	if planErr != nil {
		return blockOnEffects(planErr)
	}
	// Bound profiles bring their credentials, as if chosen at launch.
	withBound := map[string][]string{}
	for id, keys := range dependencyProfiles {
		withBound[id] = append([]string(nil), keys...)
	}
	for id, bound := range plan.ProfilesByAgent() {
		for _, profileID := range bound {
			withBound[id] = appendUniqueProfileKey(withBound[id], profileID)
		}
	}
	profiles := map[string]configuredDependencyProfile{}
	for id, profile := range depCatalog.Profiles {
		profiles[id] = configuredFromProfile(profile)
	}
	// A system default's profile not yet stored brings its credentials
	// too: the launch stores it.
	for id, profile := range depCatalog.Virtual {
		profiles[id] = configuredFromProfile(profile)
	}
	// Each agent's profiles bring the credentials of the version it is bound
	// at (implementation-version-per-launch.md).
	resolved, err := resolveGuildCredentialRequirementsAt(spec, withBound, reg, profiles, guild.AgentProfileVersions(depCatalog, spec, plan), depCatalog, orgID)
	if err != nil {
		return blockOnEffects(err)
	}
	catalog, err := resolveCatalogCredentialRequirements(spec, profiles)
	if err != nil {
		return blockOnEffects(err)
	}
	resolved = append(resolved, catalog)
	response, err := s.evaluateResolvedRequirements(resolved, spec, orgID, ectx.signInUser())
	if err != nil {
		return blockOnEffects(err)
	}
	s.addDependencyRequirements(&response, depCatalog, plan, spec.App(), orgID, ectx.signInUser())
	addEffectRequirements(&response, effects)
	s.addAppDependencyRequirements(&response, spec, orgID, ectx)
	response.Profiles = boundProfiles(plan)
	return response, nil
}

// boundProfiles lists, sorted and once each, the profiles a binding plan
// binds any agent's needs to.
func boundProfiles(plan *dependencies.Resolution) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, bound := range plan.ProfilesByAgent() {
		for _, id := range bound {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// replyRequirementsError answers a launch whose requirements couldn't be
// checked: 422 with the reason when the spec, its launch choices or the
// organization's profiles caused it (a dependency cycle, a launch choice
// for a shared need, an untyped need), else 500.
func replyRequirementsError(w http.ResponseWriter, err error) {
	if guild.IsLockUnreadable(err) {
		// A lock this server can't read fails as a misconfiguration
		// (forge_misconfigured), never with another version.
		slog.Error("a launch's lock can't be read where its needs are resolved", "reason", launchevents.ReasonInternalError,
			"cause", launchevents.CauseForgeMisconfigured, "error", err)
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if dependencies.IsSpecError(err) {
		ReplyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	ReplyError(w, http.StatusInternalServerError, "failed to check launch requirements: "+err.Error())
}

// bindDependencyHref is where a "dependency" requirement's action binds the
// need: the dependency bindings API.
const bindDependencyHref = "/rustic/catalog/dependency-bindings"

// choicesFor is what an unbound need may be bound to, in Forge's order, as
// far as the launch fields left unchanged that target it allow.
func choicesFor(catalog *dependencies.Catalog, need registry.Need, unbound dependencies.UnboundNeed, ready func(*dependencies.Profile) bool) []dependencies.Choice {
	for _, limit := range unbound.Limits {
		need.Capabilities = append(append([]string(nil), need.Capabilities...), limit.Capabilities...)
	}
	return dependencies.AllowedChoices(catalog.Choices(need, unbound.PreferredImplementation, ready), unbound.Limits)
}

// addDependencyRequirements adds a "dependency" requirement for each need
// no binding covers. They block the launch: no need is optional, since
// organization defaults cover the common ones.
func (s *Server) addDependencyRequirements(response *LaunchPreflightResponse, catalog *dependencies.Catalog, plan *dependencies.Resolution, app *protocol.AppRef, orgID, userID string) {
	ready := func(profile *dependencies.Profile) bool { return s.profileReady(orgID, userID, profile) }
	for _, unbound := range plan.Unbound {
		need := unbound.Need
		label := need.Key
		if need.Type != "" {
			label = need.Key + " (" + need.Type + ")"
		}
		dependency := &LaunchDependencyNeed{
			Key: need.Key, ProvidedType: need.Type, Scopes: append([]string{}, need.Scopes...),
			Capabilities: append([]string{}, need.Capabilities...), Shared: unbound.BoundOnce(),
			AgentIDs: append([]string{}, unbound.AgentIDs...), AgentNames: append([]string{}, unbound.AgentNames...),
			PreferredImplementation: unbound.PreferredImplementation,
			Via:                     append([]string{}, unbound.Via...), ViaNames: append([]string{}, unbound.ViaNames...),
			Reasons: append([]string(nil), unbound.Reasons...),
			Choices: choicesFor(catalog, need, unbound, ready),
		}
		if dependency.Choices == nil {
			dependency.Choices = []dependencies.Choice{}
		}
		if app != nil {
			dependency.AppID = app.ID
		}
		if missing := unbound.NoFittingVersion; missing != nil {
			dependency.NoFittingVersion = &LaunchNoFittingVersion{
				ProfileID: missing.ProfileID, ProfileName: missing.ProfileName, ImplementationID: missing.ImplementationID,
				SavedVersion: missing.SavedVersion, VersionsConsidered: append([]string{}, missing.VersionsConsidered...),
				AppID: missing.AppID, AppVersion: missing.AppVersion,
			}
		}
		sources := make([]CredentialRequirementSource, 0, len(unbound.AgentIDs))
		for i, id := range unbound.AgentIDs {
			source := CredentialRequirementSource{AgentID: id, Origin: "agent"}
			if i < len(unbound.AgentNames) {
				source.AgentName = unbound.AgentNames[i]
			}
			sources = append(sources, source)
		}
		response.Requirements = append(response.Requirements, LaunchRequirement{
			ID:   opaqueRequirementID("dependency", need.Key+"\x00"+need.Type),
			Kind: "dependency", Label: label, Status: "missing", Scopes: []string{}, Sources: sources,
			Action:     &LaunchRequirementAction{Kind: "bind_dependency", Method: http.MethodPut, Href: bindDependencyHref},
			Dependency: dependency,
		})
		response.Ready = false
		response.Status = "blocked"
	}
}

// profileReady reports whether every credential a profile needs, but those
// it marks optional, is configured for the organization, or for a
// per-person sign-in, for the person.
func (s *Server) profileReady(orgID, userID string, profile *dependencies.Profile) bool {
	for _, secret := range profile.Requirements.Secrets {
		if isOptional(secret.Optional) {
			continue
		}
		if s.secretManager == nil || !s.secretManager.Exists(orgID, secret.Key) {
			return false
		}
	}
	for _, need := range profile.Requirements.OAuth {
		if isOptional(need.Optional) {
			continue
		}
		if s.oauthManager == nil || !s.oauthManager.ProviderExists(orgID, need.Provider) || !s.oauthManager.ProviderVisible(need.Provider, orgID, userID) {
			return false
		}
		if len(s.oauthManager.UndeclaredScopes(orgID, need.Provider, need.Scopes)) > 0 {
			return false
		}
		subject, err := s.oauthManager.Subject(orgID, userID, need.Provider)
		if err != nil {
			return false
		}
		if ok, _, err := s.oauthManager.ConnectionSatisfiesScopes(subject, need.Provider, need.Scopes); err != nil || !ok {
			return false
		}
	}
	return true
}

// evaluateResolvedRequirements merges resolved requirements by credential and checks each
// against the organization's secrets and connections.
//
// userID is the person whose sign-ins a per-person provider uses: the
// guild's owner, or "" for a launch no one is behind (a service).
func (s *Server) evaluateResolvedRequirements(resolved []resolvedAgentCredentialRequirements, spec *protocol.GuildSpec, orgID, userID string) (LaunchPreflightResponse, error) {

	secretRequirements := map[string]*LaunchRequirement{}
	oauthRequirements := map[string]*LaunchRequirement{}
	secretMandatory := map[string]bool{}
	oauthMandatory := map[string]bool{}
	for _, agent := range resolved {
		for _, secret := range agent.Secrets {
			requirement := secretRequirements[secret.Need.Key]
			if requirement == nil {
				requirement = &LaunchRequirement{
					ID: opaqueRequirementID("secret", secret.Need.Key), Kind: "secret", Label: secret.Need.Label,
					Scopes: []string{}, Sources: []CredentialRequirementSource{}, secretKey: secret.Need.Key,
				}
				secretRequirements[secret.Need.Key] = requirement
			} else if requirement.Label != secret.Need.Label {
				return LaunchPreflightResponse{}, fmt.Errorf("conflicting labels for secret %q", secret.Need.Key)
			}
			secretMandatory[secret.Need.Key] = secretMandatory[secret.Need.Key] || !isOptional(secret.Need.Optional)
			for _, source := range secret.Sources {
				requirement.Sources = appendSource(requirement.Sources, source)
			}
		}
		for _, oauthNeed := range agent.OAuth {
			requirement := oauthRequirements[oauthNeed.Need.Provider]
			if requirement == nil {
				requirement = &LaunchRequirement{
					ID: opaqueRequirementID("oauth", oauthNeed.Need.Provider), Kind: "oauth", Label: oauthNeed.Need.Label,
					Scopes: []string{}, Sources: []CredentialRequirementSource{}, provider: oauthNeed.Need.Provider,
				}
				oauthRequirements[oauthNeed.Need.Provider] = requirement
			} else if requirement.Label != oauthNeed.Need.Label {
				return LaunchPreflightResponse{}, fmt.Errorf("conflicting labels for OAuth provider %q", oauthNeed.Need.Provider)
			}
			oauthMandatory[oauthNeed.Need.Provider] = oauthMandatory[oauthNeed.Need.Provider] || !isOptional(oauthNeed.Need.Optional)
			for _, scope := range oauthNeed.Need.Scopes {
				if !containsFold(requirement.Scopes, scope) {
					requirement.Scopes = append(requirement.Scopes, scope)
				}
			}
			for _, source := range oauthNeed.Sources {
				requirement.Sources = appendSource(requirement.Sources, source)
			}
		}
	}

	identities := make([]string, 0, len(secretRequirements)+len(oauthRequirements))
	for key := range secretRequirements {
		identities = append(identities, "secret\x00"+key)
	}
	for provider := range oauthRequirements {
		identities = append(identities, "oauth\x00"+provider)
	}
	sort.Strings(identities)
	response := LaunchPreflightResponse{Ready: true, Status: "ready", Requirements: []LaunchRequirement{}, Profiles: []string{}}
	for _, identity := range identities {
		parts := strings.SplitN(identity, "\x00", 2)
		var requirement *LaunchRequirement
		if parts[0] == "secret" {
			requirement = secretRequirements[parts[1]]
			requirement.Optional = !secretMandatory[parts[1]]
		} else {
			requirement = oauthRequirements[parts[1]]
			requirement.Optional = !oauthMandatory[parts[1]]
			sort.Strings(requirement.Scopes)
		}
		if err := s.setRequirementStatus(requirement, orgID, userID); err != nil {
			return LaunchPreflightResponse{}, err
		}
		if !requirement.Optional && requirement.Status != "configured" {
			response.Ready = false
			response.Status = "blocked"
		}
		response.Requirements = append(response.Requirements, *requirement)
	}
	response.Fingerprint = materializationFingerprint(spec, orgID)
	return response, nil
}

// setRequirementStatus fills in a requirement's status and the action that
// resolves it, from the organization's secrets and OAuth connections. A
// per-person provider's connection is userID's own; a provider userID
// can't see, or a per-person one with no person, is unavailable.
func (s *Server) setRequirementStatus(requirement *LaunchRequirement, orgID, userID string) error {
	if requirement.Kind == "secret" {
		if s.secretManager != nil && s.secretManager.Exists(orgID, requirement.secretKey) {
			requirement.Status = "configured"
			requirement.Action = &LaunchRequirementAction{Kind: "replace_secret", Method: http.MethodPost}
		} else {
			requirement.Status = "missing"
			requirement.Action = &LaunchRequirementAction{Kind: "set_secret", Method: http.MethodPost}
		}
		return nil
	}
	// A provider no one defines, or one that doesn't allow the scopes, is
	// refused here, naming it: a missing provider no longer stops Forge
	// (oauth-providers.md §4).
	if s.oauthManager == nil || !s.oauthManager.ProviderExists(orgID, requirement.provider) || !s.oauthManager.ProviderVisible(requirement.provider, orgID, userID) {
		requirement.Status = "provider_unavailable"
		requirement.Detail = fmt.Sprintf("No sign-in provider named %s.", requirement.provider)
		return nil
	}
	if undeclared := s.oauthManager.UndeclaredScopes(orgID, requirement.provider, requirement.Scopes); len(undeclared) > 0 {
		requirement.Status = "provider_unavailable"
		requirement.Detail = fmt.Sprintf("The sign-in provider %s doesn't allow the scope %s.", requirement.provider, undeclared[0])
		return nil
	}
	subject, err := s.oauthManager.Subject(orgID, userID, requirement.provider)
	if err != nil {
		requirement.Status = "provider_unavailable"
		requirement.Detail = err.Error()
		return nil
	}
	ready, missing, err := s.oauthManager.ConnectionSatisfiesScopes(subject, requirement.provider, requirement.Scopes)
	if err != nil {
		return err
	}
	if ready {
		requirement.Status = "configured"
		requirement.Action = s.oauthAction("reconnect_oauth", orgID, requirement.provider)
		// A connection whose token expired and cannot be renewed has to be made again.
		if _, err := s.oauthManager.GetAccessToken(context.Background(), subject, requirement.provider); errors.Is(err, oauth.ErrRefreshFailed) {
			requirement.Status = "expired"
		}
		return nil
	}
	requirement.MissingScopes = missing
	connected, err := s.oauthManager.IsConnected(subject, requirement.provider)
	if err != nil {
		return err
	}
	requirement.Status = "missing"
	if connected {
		requirement.Status = "insufficient_scope"
	}
	requirement.Action = s.oauthAction("connect_oauth", orgID, requirement.provider)
	return nil
}

// oauthAction is a connect or reconnect action for an organization's
// provider: what the caller must send, and the permission an organization
// sign-in needs.
func (s *Server) oauthAction(kind, orgID, providerID string) *LaunchRequirementAction {
	secret := s.oauthManager.RequiresClientSecret(orgID, providerID)
	action := &LaunchRequirementAction{
		Kind: kind, Method: http.MethodPost,
		RequiresClientCredentials: s.oauthManager.RequiresClientCredentials(orgID, providerID),
		RequiresClientSecret:      &secret,
	}
	if !s.oauthManager.PerPerson(orgID, providerID) {
		action.Permission = PermissionOrgIntegrationsManage
	}
	return action
}

func materializationFingerprint(spec *protocol.GuildSpec, orgID string) string {
	var normalized map[string]interface{}
	raw, _ := json.Marshal(spec)
	_ = json.Unmarshal(raw, &normalized)
	delete(normalized, "name")
	snapshot, _ := json.Marshal(struct {
		OrganizationID string                 `json:"organization_id"`
		Spec           map[string]interface{} `json:"spec"`
	}{OrganizationID: orgID, Spec: normalized})
	sum := sha256.Sum256(snapshot)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Server) handlePreflightGuildFromBlueprint() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		blueprintID := r.PathValue("blueprint_id")
		var req LaunchGuildFromBlueprintRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json")
			return
		}
		userID, orgID, ok := s.requestIdentity(w, r, req.UserID, req.OrgID)
		if !ok {
			return
		}
		req.UserID, req.OrgID = userID, orgID
		if req.GuildID == nil || strings.TrimSpace(*req.GuildID) == "" || req.GuildName == "" || req.UserID == "" || req.OrgID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "guild_id, guild_name, user_id and org_id are required")
			return
		}
		if !s.checkShareWithOrg(w, r, req) {
			return
		}
		blueprint, err := s.store.GetBlueprint(blueprintID)
		if err != nil {
			if err == store.ErrNotFound {
				ReplyError(w, http.StatusNotFound, "Blueprint not found")
			} else {
				ReplyError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		if replySupersededBlueprint(w, s.store, blueprint.ID) {
			return
		}
		allowed, err := canLaunchBlueprint(s.store, blueprint, req.UserID, req.OrgID)
		if err != nil || !allowed {
			if err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
			} else {
				ReplyError(w, http.StatusForbidden, "Insufficient permissions to launch")
			}
			return
		}
		launch, err := materializeBlueprintLaunch(s.store, blueprint, req)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		response, err := s.evaluateRequirements(launch.Spec, launch.DependencyProfiles, req.OrgID, effectContext{ownerID: req.UserID, service: req.AsService}.withBindings(launch.Bindings))
		if err != nil {
			replyRequirementsError(w, err)
			return
		}
		s.rememberLaunchPreflight(&response, req.UserID, req.OrgID, blueprintID)
		ReplyJSON(w, http.StatusOK, response)
	}
}
