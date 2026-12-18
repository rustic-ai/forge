package api

import (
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
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
)

// Effect requirements (effect-consent.md, "One evaluator").
//
// Every path that starts a new launch evaluates the guild's effects, directly
// after the catalog is loaded and before credentials, so a credential error
// can't skip them. An effect switched on and not agreed is an "effect"
// requirement with reason effect_not_agreed; a desktop-only effect on hosted
// Forge is one with reason effect_unavailable_here. The guild's owner agrees:
// an agreement for the organization, or for the owner, covers it.

// Effect requirement reasons and statuses.
const (
	requirementKindEffect = "effect"

	// EffectNotAgreed is an effect switched on that no agreement covers.
	EffectNotAgreed = "effect_not_agreed"
	// EffectUnavailableHere is a desktop-only effect on hosted Forge.
	EffectUnavailableHere = "effect_unavailable_here"
	// EffectCheckFailed is an effect evaluation that couldn't run.
	EffectCheckFailed = "effect_check_failed"
	// UnknownResolver is a resolver class no implementation has that could
	// hide an effect: an implementation that declares effects has its class
	// name.
	UnknownResolver = "unknown_resolver"

	effectStatusUnavailable = "unavailable"
	effectStatusCheckFailed = "check_failed"

	// allowEffectHref is where an effect requirement's Allow action records
	// the agreement, in the form other requirement actions name theirs.
	allowEffectHref = "/rustic/api/effect-agreements"
)

// LaunchEffect describes the effect of an "effect" requirement: the
// declaration, who declares it and who uses it.
type LaunchEffect struct {
	// ID is the effect's kind: opens-window or browser-profile.
	ID      string                 `json:"id"`
	Summary string                 `json:"summary"`
	Where   string                 `json:"where,omitempty"`
	When    map[string]interface{} `json:"when,omitempty"`
	// DeclarationSHA256 hashes the id, where and summary: what an agreement
	// covers.
	DeclarationSHA256 string `json:"declaration_sha256"`
	// SourceKind is implementation or agent; SourceID the implementation id,
	// or "<app id>:<class>" ("platform:<class>") for an agent's class.
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
	// SourceName is what the row names the cause by: the profile's or the
	// agent's name.
	SourceName string `json:"source_name"`
	// ProfileID is the profile that causes it, when one does.
	ProfileID             string `json:"profile_id,omitempty"`
	ImplementationID      string `json:"implementation_id,omitempty"`
	ImplementationVersion string `json:"implementation_version,omitempty"`
	AgentClass            string `json:"agent_class,omitempty"`
	AppID                 string `json:"app_id,omitempty"`
	// NeedKeys are the dependency keys whose binding causes it, and
	// ProvidedType their type: what Change profile rebinds.
	NeedKeys     []string `json:"need_keys,omitempty"`
	ProvidedType string   `json:"provided_type,omitempty"`
	// Guild is set for a binding in the guild's dependency map, which every
	// agent may use.
	Guild bool `json:"guild"`
	// AgreementID and AgreementScope name the agreement that covers it, for
	// a configured row.
	AgreementID    string `json:"agreement_id,omitempty"`
	AgreementScope string `json:"agreement_scope,omitempty"`
}

// effectContext is who and what a launch's effects are evaluated for.
type effectContext struct {
	// ownerID is the guild's owner, whose agreement covers it: the stored
	// creator, or the caller of a new launch, who becomes the creator.
	ownerID string
	// stored is a launch of a stored guild (relaunch, retry, an added agent):
	// it keeps the guild's bindings, so its rows offer no Change profile.
	stored bool
	// appFor names a stored agent's app version when its spec doesn't.
	appFor func(agentID string) *protocol.AppRef
	// service is a launch of a service: no one is behind it, so it can't
	// use a per-person sign-in (profile-schema.md, "Per-person sign-ins").
	service bool
	// dependencyDepth counts the required services a check has followed to
	// get here (guild-dependencies.md): a service's requirements shown with
	// the launch that needs it.
	dependencyDepth int
	// bindings are a new launch's service bindings, from its materialization,
	// when bindingsGiven; otherwise a check reads the guild's stored ones
	// (guild-dependencies.md, "Where it is computed").
	bindings      []serviceBinding
	bindingsGiven bool
}

// withBindings is the context for a launch whose bindings come from its
// materialization rather than the table.
func (e effectContext) withBindings(bindings []serviceBinding) effectContext {
	e.bindings, e.bindingsGiven = bindings, true
	return e
}

// signInUser is the person whose per-person sign-ins the launch uses: its
// owner, or no one for a service.
func (e effectContext) signInUser() string {
	if e.service {
		return ""
	}
	return e.ownerID
}

// storedEffectContext is the effect context of a stored guild: its owner from
// the database, never a principal from the request.
func storedEffectContext(model *store.GuildModel) effectContext {
	return effectContext{
		ownerID: model.CreatedBy, stored: true, service: isServiceGuild(model.Properties),
		appFor: func(agentID string) *protocol.AppRef { return guild.AppRefForAgent(model.Properties, agentID) },
	}
}

// effectReaders reads, from the database every server shares, an app
// version's own registry entry and props schema for a class, once each per
// evaluation.
type effectReaders struct {
	db    store.DependencyStore
	cache map[string]*store.AppAgentEntry
}

func (r *effectReaders) row(app *protocol.AppRef, className string) *store.AppAgentEntry {
	if app == nil || app.ID == "" || r.db == nil {
		return nil
	}
	key := app.ID + "@" + app.Version + "\x00" + className
	if row, ok := r.cache[key]; ok {
		return row
	}
	row, err := r.db.GetAppAgentEntry(app.ID, app.Version, className)
	if err != nil {
		row = nil
	}
	r.cache[key] = row
	return row
}

func (r *effectReaders) entry(app *protocol.AppRef, className string) *registry.AgentRegistryEntry {
	row := r.row(app, className)
	if row == nil || len(row.Entry) == 0 {
		return nil
	}
	var entry registry.AgentRegistryEntry
	if json.Unmarshal(row.Entry, &entry) != nil {
		return nil
	}
	return &entry
}

func (r *effectReaders) propsSchema(app *protocol.AppRef, className string) map[string]interface{} {
	row := r.row(app, className)
	if row == nil || len(row.Catalog) == 0 {
		return nil
	}
	var catalog struct {
		Schema map[string]interface{} `json:"agent_props_schema"`
	}
	if json.Unmarshal(row.Catalog, &catalog) != nil {
		return nil
	}
	return catalog.Schema
}

// profileKeysOf maps each profile a binding plan binds to the need keys it
// binds.
func profileKeysOf(plan *dependencies.Resolution) map[string][]string {
	out := map[string][]string{}
	if plan == nil {
		return out
	}
	for _, bound := range plan.Bound {
		if !containsString(out[bound.ProfileID], bound.Need.Key) {
			out[bound.ProfileID] = append(out[bound.ProfileID], bound.Need.Key)
		}
	}
	return out
}

// guildEffects evaluates a guild's effects and the agreements that can cover
// them. Every failure is an EffectCheckError.
func guildEffects(db store.Store, reg *registry.Registry, deployment Deployment, catalog *dependencies.Catalog, spec *protocol.GuildSpec,
	agentProfiles map[string][]string, agentVersions map[string]map[string]string, agentIDs []string, orgID string, ectx effectContext) ([]guild.GuildEffect, []store.DependencyEffectAgreement, error) {
	readers := &effectReaders{db: db, cache: map[string]*store.AppAgentEntry{}}
	effects, err := guild.EffectsOf(guild.EffectsInput{
		Spec: spec, Catalog: catalog, AgentProfiles: agentProfiles, AgentVersions: agentVersions, AgentIDs: agentIDs, Registry: reg,
		Deployment: string(deployment), AppFor: ectx.appFor, AgentEntry: readers.entry, PropsSchema: readers.propsSchema,
	})
	if err != nil {
		if guild.IsEffectCheckError(err) {
			return nil, nil, err
		}
		return nil, nil, &guild.EffectCheckError{Err: err}
	}
	if len(effects) == 0 {
		return nil, nil, nil
	}
	agreements, err := db.ListActiveEffectAgreements(orgID, ectx.ownerID)
	if err != nil {
		return nil, nil, &guild.EffectCheckError{Err: fmt.Errorf("read effect agreements: %w", err)}
	}
	return effects, agreements, nil
}

// coveringAgreement returns the agreement that covers an effect for an
// owner: the organization's, else the owner's own.
func coveringAgreement(effect guild.GuildEffect, agreements []store.DependencyEffectAgreement, ownerID string) *store.DependencyEffectAgreement {
	var own *store.DependencyEffectAgreement
	for i := range agreements {
		a := &agreements[i]
		if a.SourceKind != effect.SourceKind || a.SourceID != effect.SourceID || a.EffectID != effect.Effect.ID || a.DeclarationSHA256 != effect.Declaration {
			continue
		}
		if a.Scope == store.EffectScopeOrg {
			return a
		}
		if a.Scope == store.EffectScopeUser && ownerID != "" && a.UserID == ownerID && own == nil {
			own = a
		}
	}
	return own
}

// effectRequirements turns a guild's effects into "effect" requirements: one
// per effect, configured when an agreement covers it. profileKeys maps a
// profile to the need keys it binds; profiles is the catalog, for types.
func effectRequirements(effects []guild.GuildEffect, agreements []store.DependencyEffectAgreement, ectx effectContext,
	profileKeys map[string][]string, catalog *dependencies.Catalog) []LaunchRequirement {
	out := []LaunchRequirement{}
	for _, effect := range effects {
		out = append(out, effectRequirement(effect, agreements, ectx, profileKeys, catalog))
	}
	return out
}

func effectRequirement(effect guild.GuildEffect, agreements []store.DependencyEffectAgreement, ectx effectContext,
	profileKeys map[string][]string, catalog *dependencies.Catalog) LaunchRequirement {
	described := &LaunchEffect{
		ID: effect.Effect.ID, Summary: effect.Effect.Summary, Where: effect.Effect.Where, When: effect.Effect.When,
		DeclarationSHA256: effect.Declaration, SourceKind: effect.SourceKind, SourceID: effect.SourceID, SourceName: effect.SourceName,
		ProfileID: effect.ProfileID, ImplementationID: effect.ImplementationID, ImplementationVersion: effect.ImplementationVersion,
		AgentClass: effect.AgentClass, AppID: effect.AppID, Guild: effect.Guild,
	}
	if effect.ProfileID != "" {
		described.NeedKeys = append([]string(nil), profileKeys[effect.ProfileID]...)
		sort.Strings(described.NeedKeys)
		if catalog != nil {
			if profile := catalog.Lookup(effect.ProfileID); profile != nil {
				described.ProvidedType = profile.ProvidedType
			}
		}
	}
	sources := []CredentialRequirementSource{}
	if effect.ProfileID != "" {
		sources = append(sources, CredentialRequirementSource{Origin: "profile", ProfileKey: effect.ProfileID, ProfileName: effect.SourceName})
	}
	for i, id := range effect.AgentIDs {
		source := CredentialRequirementSource{AgentID: id, Origin: "agent"}
		if i < len(effect.AgentNames) {
			source.AgentName = effect.AgentNames[i]
		}
		sources = append(sources, source)
	}
	requirement := LaunchRequirement{
		ID:   opaqueRequirementID(requirementKindEffect, effect.Key()),
		Kind: requirementKindEffect, Label: strings.TrimSpace(effect.Effect.Summary),
		Scopes: []string{}, Sources: sources, Effect: described,
	}
	changeProfile := (*LaunchRequirementAction)(nil)
	if effect.ProfileID != "" && !ectx.stored {
		changeProfile = &LaunchRequirementAction{Kind: "bind_dependency", Method: http.MethodPut, Href: bindDependencyHref}
	}
	switch {
	case effect.UnknownResolver:
		requirement.Label = fmt.Sprintf("Resolver %s matches no dependency implementation this Forge knows", effect.SourceID)
		requirement.Status, requirement.Reason = "missing", UnknownResolver
	case effect.Unavailable:
		requirement.Status, requirement.Reason = effectStatusUnavailable, EffectUnavailableHere
		if changeProfile != nil {
			requirement.Action = changeProfile
			requirement.Actions = []LaunchRequirementAction{*changeProfile}
		}
	default:
		if agreement := coveringAgreement(effect, agreements, ectx.ownerID); agreement != nil {
			requirement.Status = "configured"
			described.AgreementID, described.AgreementScope = agreement.ID, agreement.Scope
			break
		}
		requirement.Status, requirement.Reason = "missing", EffectNotAgreed
		allow := LaunchRequirementAction{Kind: "allow_effect", Method: http.MethodPost, Href: allowEffectHref, Body: &EffectAgreementRequest{
			Scope: store.EffectScopeUser, SourceKind: effect.SourceKind, SourceID: effect.SourceID,
			EffectID: effect.Effect.ID, DeclarationSHA256: effect.Declaration,
		}}
		requirement.Action = &allow
		requirement.Actions = []LaunchRequirementAction{allow}
		if changeProfile != nil {
			requirement.Actions = append(requirement.Actions, *changeProfile)
		}
	}
	return requirement
}

// unmetEffects lists the effect requirements that block a launch.
func unmetEffects(requirements []LaunchRequirement) []LaunchRequirement {
	var out []LaunchRequirement
	for _, requirement := range requirements {
		if requirement.Kind == requirementKindEffect && requirement.Status != "configured" {
			out = append(out, requirement)
		}
	}
	return out
}

// addEffectRequirements adds effect requirements to a response, blocking it
// when one isn't met.
func addEffectRequirements(response *LaunchPreflightResponse, requirements []LaunchRequirement) {
	response.Requirements = append(response.Requirements, requirements...)
	if len(unmetEffects(requirements)) > 0 {
		response.Ready = false
		response.Status = "blocked"
	}
}

// effectsBlockedResponse is a blocked response holding only effect
// requirements, for a launch whose other requirements couldn't be checked.
func effectsBlockedResponse(requirements []LaunchRequirement, spec *protocol.GuildSpec, orgID string) LaunchPreflightResponse {
	response := LaunchPreflightResponse{Ready: true, Status: "ready", Requirements: []LaunchRequirement{}, Profiles: []string{}}
	addEffectRequirements(&response, requirements)
	response.Fingerprint = materializationFingerprint(spec, orgID)
	return response
}

// effectCheckFailedResponse refuses a launch whose effects couldn't be
// checked: one effect requirement with reason effect_check_failed, which no
// agreement clears; trying again does once the check can run.
func effectCheckFailedResponse(err error, spec *protocol.GuildSpec, orgID string) *LaunchPreflightResponse {
	slog.Warn("could not check what a launch's agents do outside the chat window", "error", err)
	response := LaunchPreflightResponse{
		Status: "blocked", Ready: false, Profiles: []string{},
		Requirements: []LaunchRequirement{{
			ID: opaqueRequirementID(requirementKindEffect, EffectCheckFailed), Kind: requirementKindEffect,
			Label:  "Forge couldn't check what this chat's agents do outside this window. Try again.",
			Status: effectStatusCheckFailed, Reason: EffectCheckFailed, Scopes: []string{}, Sources: []CredentialRequirementSource{},
		}},
	}
	response.Fingerprint = materializationFingerprint(spec, orgID)
	return &response
}

// effectRefusalDetail words a refusal for effects not agreed, naming each
// effect and its source.
func effectRefusalDetail(unmet []LaunchRequirement) string {
	parts := make([]string, 0, len(unmet))
	for _, requirement := range unmet {
		if requirement.Effect == nil {
			parts = append(parts, requirement.Label)
			continue
		}
		part := fmt.Sprintf("%s (%s, from %s)", strings.TrimSuffix(strings.TrimSpace(requirement.Effect.Summary), "."), requirement.Effect.ID, requirement.Effect.SourceName)
		if requirement.Reason == EffectUnavailableHere {
			part += ", which this server can't do"
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "This chat needs your agreement"
	}
	return "This chat needs your agreement: " + strings.Join(parts, "; ")
}

// effectRefusal is the body of a 422 refusing a launch for its effects.
type effectRefusal struct {
	Detail       string              `json:"detail"`
	Reason       string              `json:"reason"`
	Requirements []LaunchRequirement `json:"requirements"`
}

// replyEffectRefusal answers 422 for effects not agreed, or effect_check_failed
// for a check that couldn't run.
func replyEffectRefusal(w http.ResponseWriter, unmet []LaunchRequirement, checkErr error) {
	if checkErr != nil {
		slog.Warn("could not check what a launch's agents do outside the chat window", "error", checkErr)
		ReplyJSON(w, http.StatusUnprocessableEntity, effectRefusal{
			Detail: "Forge couldn't check what this chat's agents do outside this window; try again",
			Reason: EffectCheckFailed, Requirements: []LaunchRequirement{},
		})
		return
	}
	// The reason names what the user can do: agree, else change what the
	// chat uses.
	reason := ""
	for _, want := range []string{EffectNotAgreed, UnknownResolver, EffectUnavailableHere} {
		for _, requirement := range unmet {
			if reason == "" && requirement.Reason == want {
				reason = want
			}
		}
	}
	if reason == "" {
		reason = EffectNotAgreed
	}
	ReplyJSON(w, http.StatusUnprocessableEntity, effectRefusal{Detail: effectRefusalDetail(unmet), Reason: reason, Requirements: unmet})
}

// launchEffectRequirements evaluates a launch's effects on its own: it loads
// the catalog and the binding plan (a plan that can't be made adds no
// profiles: the stored maps hold a stored guild's bindings, and a new launch
// the plan can't bind doesn't start). agentIDs limits the agents (nil for
// all); the guild's map is evaluated either way.
func launchEffectRequirements(db store.Store, reg *registry.Registry, deployment Deployment, spec *protocol.GuildSpec,
	launchProfiles map[string][]string, agentIDs []string, orgID string, ectx effectContext) ([]LaunchRequirement, error) {
	catalog, err := dependencies.LoadCatalog(db, orgID)
	if err != nil {
		return nil, &guild.EffectCheckError{Err: fmt.Errorf("load dependency profiles: %w", err)}
	}
	plan, _ := guild.BindingPlanWith(catalog, spec, db, launchProfiles)
	return effectRequirementsWith(db, reg, deployment, catalog, plan, spec, launchProfiles, agentIDs, orgID, ectx)
}

// effectRequirementsWith is launchEffectRequirements with the catalog and
// plan loaded; plan may be nil.
func effectRequirementsWith(db store.Store, reg *registry.Registry, deployment Deployment, catalog *dependencies.Catalog, plan *dependencies.Resolution,
	spec *protocol.GuildSpec, launchProfiles map[string][]string, agentIDs []string, orgID string, ectx effectContext) ([]LaunchRequirement, error) {
	if db == nil {
		return []LaunchRequirement{}, nil
	}
	agentProfiles := map[string][]string{}
	for id, keys := range launchProfiles {
		agentProfiles[id] = append([]string(nil), keys...)
	}
	if plan != nil {
		for id, bound := range plan.ProfilesByAgent() {
			for _, profileID := range bound {
				agentProfiles[id] = appendUniqueProfileKey(agentProfiles[id], profileID)
			}
		}
	}
	effects, agreements, err := guildEffects(db, reg, deployment, catalog, spec, agentProfiles, guild.AgentProfileVersions(catalog, spec, plan), agentIDs, orgID, ectx)
	if err != nil {
		return nil, err
	}
	return effectRequirements(effects, agreements, ectx, profileKeysOf(plan), catalog), nil
}

// SpawnEffectRefusal checks, at intake, the effects of one agent of a stored
// guild (the guild's map, the agent's map and profiles, and its class) for
// the guild's creator, from the database: no caller-supplied map can hide an
// effect (effect-consent.md, "A refusal at intake"). It returns a message
// naming the effects not agreed and their sources, "" when the spawn may go
// on, and an error when the check can't run, so the request is redelivered.
func SpawnEffectRefusal(db store.Store, reg *registry.Registry, deployment Deployment, model *store.GuildModel, agent *protocol.AgentSpec, profiles []string) (string, error) {
	spec := store.ToGuildSpec(model)
	found := false
	for i := range spec.Agents {
		if spec.Agents[i].ID == agent.ID {
			spec.Agents[i] = *agent
			found = true
		}
	}
	if !found {
		// The guild manager, or an agent not yet in the stored spec: only the
		// guild's map is evaluated for the manager, which has no effects of
		// its own.
		spec.Agents = append(spec.Agents, *agent)
	}
	requirements, err := launchEffectRequirements(db, reg, deployment, spec, map[string][]string{agent.ID: profiles}, []string{agent.ID}, model.OrganizationID, storedEffectContext(model))
	if err != nil {
		return "", err
	}
	unmet := unmetEffects(requirements)
	if len(unmet) == 0 {
		return "", nil
	}
	return effectRefusalDetail(unmet), nil
}

// EffectAgreementRequest records an agreement to one effect of one source.
type EffectAgreementRequest struct {
	// Scope is user (for the caller's own guilds) or org (an organization
	// admin's, for every guild in the organization).
	Scope             string `json:"scope"`
	SourceKind        string `json:"source_kind"`
	SourceID          string `json:"source_id"`
	EffectID          string `json:"effect_id"`
	DeclarationSHA256 string `json:"declaration_sha256"`
	// OrgID may name the caller's organization, for older clients; another
	// is refused.
	OrgID string `json:"org_id,omitempty"`
}

// EffectAgreementResponse is an agreement as the API returns it.
type EffectAgreementResponse = store.DependencyEffectAgreement

// EffectAgreementsResponse is GET /api/effect-agreements: the organization's
// agreements for a source, the caller's own, and whether the caller may give
// or withdraw the organization's.
type EffectAgreementsResponse struct {
	// Organization lists the organization's active agreements (scope org).
	Organization []store.DependencyEffectAgreement `json:"organization"`
	// Own lists the caller's own active agreements (scope user).
	Own []store.DependencyEffectAgreement `json:"own"`
	// CanManage is whether the caller holds org.effects.manage. Deprecated:
	// read GET /api/me/permissions; kept for one release.
	CanManage bool `json:"can_manage"`
}

var effectSHAPattern = func(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// declaredEffect reports whether a source declares an effect with this id and
// declaration, as the organization sees it now: an implementation's newest
// version, or an agent class's registry entry in any installed version of its
// app, or the platform's class_effects.
func (s *Server) declaredEffect(orgID, sourceKind, sourceID, effectID, declaration string) (bool, error) {
	matches := func(effects []registry.Effect) bool {
		for _, effect := range effects {
			if effect.ID == effectID && effect.DeclarationSHA256() == declaration {
				return true
			}
		}
		return false
	}
	switch sourceKind {
	case registry.EffectSourceImplementation:
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			return false, err
		}
		newest := catalog.Newest(sourceID)
		return newest != nil && matches(newest.Effects), nil
	case registry.EffectSourceAgent:
		reg, err := s.agentRegistry()
		if err != nil {
			return false, err
		}
		if className, ok := strings.CutPrefix(sourceID, registry.PlatformEffectSourcePrefix); ok {
			effects, _, _ := reg.EffectsFor(className, nil)
			return matches(effects), nil
		}
		appID, className, ok := strings.Cut(sourceID, ":")
		if !ok || appID == "" || className == "" {
			return false, nil
		}
		if matches(reg.ClassEffects(className)) {
			return true, nil
		}
		rows, err := s.store.ListAppAgentEntriesForApps([]string{appID})
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.AppID != appID || row.ClassName != className {
				continue
			}
			var entry registry.AgentRegistryEntry
			if json.Unmarshal(row.Entry, &entry) == nil && matches(entry.Effects) {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

// handleRecordEffectAgreement is POST /api/effect-agreements. scope user
// records the caller's own agreement, for the guilds they own; scope org
// needs an organization admin. A POST matching an active agreement returns it
// (200); a new one is 201.
func (s *Server) handleRecordEffectAgreement() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req EffectAgreementRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		userID, orgID, ok := s.requestIdentity(w, r, "", req.OrgID)
		if !ok {
			return
		}
		if userID == "" || orgID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "an agreement needs the caller and their organization")
			return
		}
		req.Scope = strings.TrimSpace(req.Scope)
		if req.Scope == "" {
			req.Scope = store.EffectScopeUser
		}
		var problems []string
		if req.Scope != store.EffectScopeUser && req.Scope != store.EffectScopeOrg {
			problems = append(problems, "scope must be user or org")
		}
		if req.SourceKind != registry.EffectSourceImplementation && req.SourceKind != registry.EffectSourceAgent {
			problems = append(problems, "source_kind must be implementation or agent")
		}
		if strings.TrimSpace(req.SourceID) == "" {
			problems = append(problems, "source_id is required")
		}
		if !registry.KnownEffectKind(req.EffectID) {
			problems = append(problems, fmt.Sprintf("effect_id must be one of %s", strings.Join(registry.EffectKinds, ", ")))
		}
		if !effectSHAPattern(req.DeclarationSHA256) {
			problems = append(problems, "declaration_sha256 must be 64 lowercase hex characters")
		}
		if len(problems) > 0 {
			ReplyError(w, http.StatusUnprocessableEntity, strings.Join(problems, "; "))
			return
		}
		if req.Scope == store.EffectScopeOrg && !s.orgPermission(w, r, PermissionOrgEffectsManage, "only an organization admin can agree for the organization") {
			return
		}
		declared, err := s.declaredEffect(orgID, req.SourceKind, req.SourceID, req.EffectID, req.DeclarationSHA256)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the declaration")
			return
		}
		if !declared {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s %s doesn't declare effect %s with this declaration; reload the requirements", req.SourceKind, req.SourceID, req.EffectID))
			return
		}
		agreement := &store.DependencyEffectAgreement{
			OrgID: orgID, Scope: req.Scope, SourceKind: req.SourceKind, SourceID: req.SourceID,
			EffectID: req.EffectID, DeclarationSHA256: req.DeclarationSHA256, AgreedBy: userID,
		}
		if req.Scope == store.EffectScopeUser {
			agreement.UserID = userID
		}
		stored, created, err := s.store.RecordEffectAgreement(agreement)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to record the agreement")
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		ReplyJSON(w, status, stored)
	}
}

// handleListEffectAgreements is GET /api/effect-agreements: for one source,
// the organization's agreements, the caller's own and can_manage.
func (s *Server) handleListEffectAgreements() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, orgID, ok := s.requestIdentity(w, r, "", "")
		if !ok {
			return
		}
		sourceKind := strings.TrimSpace(r.URL.Query().Get("source_kind"))
		sourceID := strings.TrimSpace(r.URL.Query().Get("source_id"))
		if sourceKind == "" || sourceID == "" {
			ReplyError(w, http.StatusUnprocessableEntity, "source_kind and source_id are required")
			return
		}
		rows, err := s.store.ListEffectAgreementsForSource(orgID, sourceKind, sourceID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read agreements")
			return
		}
		response := EffectAgreementsResponse{
			Organization: []store.DependencyEffectAgreement{}, Own: []store.DependencyEffectAgreement{}, CanManage: s.holdsOrgPermission(r, PermissionOrgEffectsManage),
		}
		for _, row := range rows {
			switch {
			case row.Scope == store.EffectScopeOrg:
				response.Organization = append(response.Organization, row)
			case row.Scope == store.EffectScopeUser && userID != "" && row.UserID == userID:
				response.Own = append(response.Own, row)
			}
		}
		ReplyJSON(w, http.StatusOK, response)
	}
}

// handleWithdrawEffectAgreement is DELETE /api/effect-agreements/{id}: an
// organization admin withdraws an organization agreement, and any user their
// own. Another's, or another organization's, is not found.
func (s *Server) handleWithdrawEffectAgreement() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, orgID, ok := s.requestIdentity(w, r, "", "")
		if !ok {
			return
		}
		id := r.PathValue("agreement_id")
		agreement, err := s.store.GetEffectAgreement(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (agreement.OrgID != orgID || agreement.WithdrawnAt != nil)) {
			ReplyError(w, http.StatusNotFound, "agreement not found")
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the agreement")
			return
		}
		switch agreement.Scope {
		case store.EffectScopeOrg:
			if !s.orgPermission(w, r, PermissionOrgEffectsManage, "only an organization admin can withdraw the organization's agreement") {
				return
			}
		default:
			if userID == "" || agreement.UserID != userID {
				ReplyError(w, http.StatusNotFound, "agreement not found")
				return
			}
		}
		if err := s.store.WithdrawEffectAgreement(id, userID, time.Now().UTC()); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "agreement not found")
				return
			}
			ReplyError(w, http.StatusInternalServerError, "failed to withdraw the agreement")
			return
		}
		withdrawn, err := s.store.GetEffectAgreement(id)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the agreement")
			return
		}
		ReplyJSON(w, http.StatusOK, withdrawn)
	}
}
