package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/oauth"
	"github.com/rustic-ai/forge/forge-go/protocol"
)

// The profile schema (profile-schema.md, "Forge serves one schema for the
// whole profile"): everything a profile of an implementation version may
// set, for one person in one organization. Studio draws the New profile
// dialog from it; Forge applies the same rules when a profile is saved.

const (
	// adminOnlyRefusal is the refusal of a member's save that sets a
	// profile's own provider, keys or sign-ins.
	adminOnlyRefusal = "Only an admin can set a profile's provider, keys or sign-ins."
	// adminOnlyNote is shown under the fields a member can't change.
	adminOnlyNote = "Only an admin can change these."
)

// profileSchemaFor builds the profile schema of an implementation version
// for a person in an organization. admin says whether the person may set a
// profile's provider, keys and sign-ins.
func (s *Server) profileSchemaFor(impl *dependencies.Implementation, orgID, userID string, admin bool) map[string]interface{} {
	settings, defs := liftDefs(impl.PropertiesSchema)
	if settings == nil {
		settings = map[string]interface{}{"type": "object"}
	}
	settings["title"] = "Settings"

	properties := map[string]interface{}{
		"description": map[string]interface{}{"type": "string", "title": "Description"},
		"aliases": map[string]interface{}{
			"type": "array", "title": "Other names", "items": map[string]interface{}{"type": "string"},
		},
		"provider":   readOnlyUnless(admin, map[string]interface{}{"type": "string", "title": "Provider"}),
		"properties": settings,
	}
	if capabilities := allowedCapabilities(impl); len(capabilities) > 0 {
		properties["capabilities"] = map[string]interface{}{
			"type": "array", "title": "Capabilities", "uniqueItems": true,
			"items":   map[string]interface{}{"type": "string", "enum": stringsToAny(capabilities)},
			"default": stringsToAny(impl.Capabilities),
		}
	}
	if len(impl.CredentialSlots) > 0 {
		properties["requirements"] = s.requirementsSchema(impl, orgID, userID, admin)
	}
	schema := map[string]interface{}{
		"type": "object", "properties": properties,
	}
	if len(defs) > 0 {
		schema["$defs"] = defs
	}
	return schema
}

// requirementsSchema is the schema of a profile's own keys and sign-ins:
// rows whose variable is one of the implementation's credential slots.
func (s *Server) requirementsSchema(impl *dependencies.Implementation, orgID, userID string, admin bool) map[string]interface{} {
	slots := make([]interface{}, 0, len(impl.CredentialSlots))
	for _, slot := range impl.CredentialSlots {
		slots = append(slots, map[string]interface{}{"const": slot.Env, "title": slot.Label})
	}
	env := map[string]interface{}{"type": "string", "oneOf": slots}

	providers := []interface{}{}
	scopes := []string{}
	ownsPrivate := false
	if s.oauthManager != nil {
		for _, provider := range s.oauthManager.ConfiguredProviders(orgID, userID) {
			providers = append(providers, map[string]interface{}{"const": provider.ID, "title": provider.DisplayName})
			for _, scope := range provider.Scopes {
				if !slices.Contains(scopes, scope) {
					scopes = append(scopes, scope)
				}
			}
			if provider.Visibility == oauth.VisibilityPrivate && provider.Owner == userID {
				ownsPrivate = true
			}
		}
	}
	sort.Strings(scopes)

	keys := map[string]interface{}{
		"type": "array", "title": "Keys",
		"description": "Keys from your organization's secrets that the model's connection uses.",
		"items": map[string]interface{}{
			"type": "object", "additionalProperties": false, "required": []interface{}{"env"},
			"properties": map[string]interface{}{
				"env":      env,
				"key":      map[string]interface{}{"type": "string"},
				"optional": map[string]interface{}{"type": "boolean", "default": false},
			},
		},
	}
	providerField := map[string]interface{}{"type": "string"}
	if len(providers) > 0 {
		providerField["oneOf"] = providers
	}
	signIns := map[string]interface{}{
		"type": "array", "title": "Sign-ins",
		"description": "Accounts people sign in to before using this profile; the sign-in is the model's key.",
		"items": map[string]interface{}{
			"type": "object", "additionalProperties": false, "required": []interface{}{"env", "provider"},
			"properties": map[string]interface{}{
				"env":      env,
				"provider": providerField,
				"scopes": map[string]interface{}{
					"type": "array", "uniqueItems": true, "items": map[string]interface{}{"type": "string", "enum": stringsToAny(scopes)},
				},
				"optional": map[string]interface{}{"type": "boolean", "default": false},
			},
		},
	}
	if len(scopes) == 0 {
		// No configured provider has scopes: none can be asked for.
		signIns["items"].(map[string]interface{})["properties"].(map[string]interface{})["scopes"] = map[string]interface{}{
			"type": "array", "maxItems": 0, "items": map[string]interface{}{"type": "string"},
		}
	}
	// A member may add a sign-in with a provider private to them, which puts
	// none of the organization's credentials at risk (profile-schema.md,
	// "Who may set what").
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"secrets": readOnlyUnless(admin, keys),
			"oauth":   readOnlyUnless(admin || ownsPrivate, signIns),
		},
	}
}

// readOnlyUnless marks a field read-only, with the note saying so, unless
// the person may change it.
func readOnlyUnless(allowed bool, field map[string]interface{}) map[string]interface{} {
	if allowed {
		return field
	}
	field["readOnly"] = true
	if description, _ := field["description"].(string); description != "" {
		field["description"] = description + " " + adminOnlyNote
	} else {
		field["description"] = adminOnlyNote
	}
	return field
}

// allowedCapabilities are the capabilities a profile of an implementation
// may claim: the implementation's and its presets'. Saving, version moves
// and defaults all apply this one rule (dependencies.AllowedCapabilities).
func allowedCapabilities(impl *dependencies.Implementation) []string {
	return dependencies.AllowedCapabilities(impl)
}

// liftDefs copies a settings schema without its $defs (or definitions),
// returned apart, with every reference rewritten to the top of the profile
// schema, where they are lifted: Pydantic's "#/$defs/..." stop resolving
// once the settings schema is nested.
func liftDefs(schema map[string]interface{}) (map[string]interface{}, map[string]interface{}) {
	if len(schema) == 0 {
		return nil, nil
	}
	copied, _ := deepCopyJSON(schema).(map[string]interface{})
	defs := map[string]interface{}{}
	for _, name := range []string{"$defs", "definitions"} {
		if values, ok := copied[name].(map[string]interface{}); ok {
			for key, value := range values {
				defs[key] = value
			}
			delete(copied, name)
		}
	}
	delete(copied, "$schema")
	delete(copied, "$id")
	rewriteRefs(copied)
	for _, value := range defs {
		rewriteRefs(value)
	}
	return copied, defs
}

func rewriteRefs(node interface{}) {
	switch value := node.(type) {
	case map[string]interface{}:
		if ref, ok := value["$ref"].(string); ok && strings.HasPrefix(ref, "#/definitions/") {
			value["$ref"] = "#/$defs/" + strings.TrimPrefix(ref, "#/definitions/")
		}
		for _, child := range value {
			rewriteRefs(child)
		}
	case []interface{}:
		for _, child := range value {
			rewriteRefs(child)
		}
	}
}

func deepCopyJSON(value interface{}) interface{} {
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out interface{}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

func stringsToAny(values []string) []interface{} {
	out := make([]interface{}, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

// handleGetProfileSchema is GET
// /catalog/dependency-implementations/{implementation_id}/versions/{version}/profile-schema:
// the profile schema of an implementation version for the caller.
func (s *Server) handleGetProfileSchema() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, ok := s.dependencyOrg(w, r)
		if !ok {
			return
		}
		implID := strings.TrimSpace(r.PathValue("implementation_id"))
		version := strings.TrimSpace(r.PathValue("version"))
		row, err := s.store.GetOrgDependencyImplementation(orgID, implID, version)
		if errors.Is(err, store.ErrNotFound) || (err == nil && !implementationRowAccepted(row)) {
			ReplyError(w, http.StatusNotFound, fmt.Sprintf("no implementation %s %s is stored", implID, version))
			return
		}
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the implementation")
			return
		}
		impl, err := dependencies.FromRecord(row)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, "failed to read the implementation")
			return
		}
		admin := s.holdsOrgPermission(r, PermissionOrgDependenciesManage)
		ReplyJSON(w, http.StatusOK, s.profileSchemaFor(impl, orgID, s.callerID(r, ""), admin))
	}
}

// ownRequirements is a profile row's own requirements, before its
// implementation's are merged in.
func ownRequirements(row *store.DependencyProfile) protocol.CredentialRequirements {
	own := protocol.NewCredentialRequirements()
	if len(row.Requirements) > 0 && string(row.Requirements) != "null" {
		_ = json.Unmarshal(row.Requirements, &own)
	}
	own.Normalize()
	return own
}

// profileSaveCheck applies the profile schema's rules to a save
// (profile-schema.md): who may set the provider, keys and sign-ins; the
// variables they may use; the providers the person can see; and the labels,
// which come from the slot or the organization, never the request.
type profileSaveCheck struct {
	s      *Server
	orgID  string
	userID string
	admin  bool
}

// refusal is a save the rules refuse, with the status to answer.
type refusal struct {
	status int
	detail string
}

func (e *refusal) Error() string { return e.detail }

// check refuses a save the rules don't allow, and fills in the labels of
// the profile's own needs. base is what a member may save unchanged: the
// preset's provider and requirements for a new profile.
func (c profileSaveCheck) check(impl *dependencies.Implementation, row *store.DependencyProfile, own *protocol.CredentialRequirements, baseProvider string, base protocol.CredentialRequirements) error {
	if !c.admin {
		if row.Provider != baseProvider {
			return &refusal{http.StatusForbidden, adminOnlyRefusal}
		}
		if !c.memberRequirementsAllowed(*own, base) {
			return &refusal{http.StatusForbidden, adminOnlyRefusal}
		}
	}
	if err := c.checkVariables(impl, *own, base); err != nil {
		return err
	}
	if c.s.oauthManager != nil {
		for _, need := range own.OAuth {
			if !c.s.oauthManager.ProviderVisible(need.Provider, c.orgID, c.userID) && !containsOAuth(base, need.Provider) {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("No sign-in provider named %s.", need.Provider)}
			}
		}
	}
	return c.label(impl, own)
}

// memberRequirementsAllowed reports whether a member's own requirements
// are the preset's, plus sign-ins with providers private to the member.
func (c profileSaveCheck) memberRequirementsAllowed(own, base protocol.CredentialRequirements) bool {
	base.Normalize()
	if !sameSecretNeeds(own.Secrets, base.Secrets) {
		return false
	}
	var rest []protocol.OAuthNeed
	for _, need := range own.OAuth {
		if c.ownsPrivate(need.Provider) && !containsOAuth(base, need.Provider) {
			continue
		}
		rest = append(rest, need)
	}
	return sameOAuthNeeds(rest, base.OAuth)
}

func (c profileSaveCheck) ownsPrivate(provider string) bool {
	if c.s.oauthManager == nil || c.userID == "" {
		return false
	}
	for _, info := range c.s.oauthManager.ConfiguredProviders(c.orgID, c.userID) {
		if info.ID == provider {
			return info.Visibility == oauth.VisibilityPrivate && info.Owner == c.userID
		}
	}
	return false
}

// checkVariables refuses own needs whose variable the implementation
// doesn't read a credential from, and own needs that repeat one of the
// implementation's with another variable. An implementation that declares
// no slots takes only needs one of its presets declares.
func (c profileSaveCheck) checkVariables(impl *dependencies.Implementation, own, base protocol.CredentialRequirements) error {
	used := map[string]bool{}
	for _, env := range envsOf(own) {
		if protocol.PlatformEnv(env) {
			return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("%s is set by Forge and can't hold a credential.", env)}
		}
		if used[env] {
			return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("Two credentials can't use %s.", env)}
		}
		used[env] = true
	}
	allowed := func(env string) bool {
		if len(impl.CredentialSlots) > 0 {
			return impl.Slot(env) != nil
		}
		return presetUses(impl, env) || requirementsUse(base, env)
	}
	for _, need := range own.Secrets {
		if !allowed(need.Env) {
			return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("%s isn't a variable this implementation reads a key from.", need.Env)}
		}
		for _, theirs := range impl.Requirements.Secrets {
			if theirs.Key == need.Key && theirs.Env != need.Env {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("the implementation already puts the key %q in %s", need.Key, theirs.Env)}
			}
		}
	}
	for _, need := range own.OAuth {
		if !allowed(need.Env) {
			return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("%s isn't a variable this implementation reads a key from.", need.Env)}
		}
		for _, theirs := range impl.Requirements.OAuth {
			if theirs.Provider == need.Provider && theirs.Env != need.Env {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("the implementation already puts the %s sign-in in %s", need.Provider, theirs.Env)}
			}
		}
	}
	// No two credentials in one variable, the implementation's included.
	for _, need := range own.Secrets {
		for _, other := range impl.Requirements.OAuth {
			if other.Env == need.Env {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("Two credentials can't use %s.", need.Env)}
			}
		}
		for _, other := range impl.Requirements.Secrets {
			if other.Env == need.Env && other.Key != need.Key {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("Two credentials can't use %s.", need.Env)}
			}
		}
	}
	for _, need := range own.OAuth {
		for _, other := range impl.Requirements.Secrets {
			if other.Env == need.Env {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("Two credentials can't use %s.", need.Env)}
			}
		}
		for _, other := range impl.Requirements.OAuth {
			if other.Env == need.Env && other.Provider != need.Provider {
				return &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("Two credentials can't use %s.", need.Env)}
			}
		}
	}
	return nil
}

// label fills in the labels of a profile's own needs: the label the
// organization already gives the key or provider, else the
// implementation's, else the slot's (a key) or the provider's name (a
// sign-in). A label never comes from the request, so a save can't make two
// labels clash.
func (c profileSaveCheck) label(impl *dependencies.Implementation, own *protocol.CredentialRequirements) error {
	secretLabels, oauthLabels := c.s.organizationLabels(c.orgID)
	for i := range own.Secrets {
		need := &own.Secrets[i]
		switch {
		case secretLabels[need.Key] != "":
			need.Label = secretLabels[need.Key]
		case implementationSecretLabel(impl, need.Key) != "":
			need.Label = implementationSecretLabel(impl, need.Key)
		case impl.Slot(need.Env) != nil:
			need.Label = impl.Slot(need.Env).Label
		case need.Label == "" || need.Label == need.Key:
			need.Label = need.Key
		}
	}
	for i := range own.OAuth {
		need := &own.OAuth[i]
		switch {
		case oauthLabels[need.Provider] != "":
			need.Label = oauthLabels[need.Provider]
		case implementationOAuthLabel(impl, need.Provider) != "":
			need.Label = implementationOAuthLabel(impl, need.Provider)
		case c.s.oauthManager != nil && c.s.oauthManager.ProviderDisplayName(c.orgID, need.Provider) != "":
			need.Label = c.s.oauthManager.ProviderDisplayName(c.orgID, need.Provider)
		default:
			need.Label = need.Provider
		}
	}
	return nil
}

// organizationLabels are the labels the organization's agents and profiles
// give each secret key and OAuth provider.
func (s *Server) organizationLabels(orgID string) (map[string]string, map[string]string) {
	secrets, providers := map[string]string{}, map[string]string{}
	add := func(requirements protocol.CredentialRequirements) {
		for _, need := range requirements.Secrets {
			if secrets[need.Key] == "" {
				secrets[need.Key] = need.Label
			}
		}
		for _, need := range requirements.OAuth {
			if providers[need.Provider] == "" {
				providers[need.Provider] = need.Label
			}
		}
	}
	if reg, err := s.agentRegistry(); err == nil && reg != nil {
		for _, className := range reg.ClassNames() {
			if entry, err := reg.Lookup(className); err == nil {
				add(entry.Requirements)
			}
		}
	}
	if catalog, err := dependencies.LoadCatalog(s.store, orgID); err == nil {
		ids := make([]string, 0, len(catalog.Profiles))
		for id := range catalog.Profiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			add(catalog.Profiles[id].Requirements)
		}
	}
	return secrets, providers
}

func implementationSecretLabel(impl *dependencies.Implementation, key string) string {
	for _, need := range impl.Requirements.Secrets {
		if need.Key == key {
			return need.Label
		}
	}
	for _, preset := range impl.Presets {
		for _, need := range preset.Requirements.Secrets {
			if need.Key == key {
				return need.Label
			}
		}
	}
	return ""
}

func implementationOAuthLabel(impl *dependencies.Implementation, provider string) string {
	for _, need := range impl.Requirements.OAuth {
		if need.Provider == provider {
			return need.Label
		}
	}
	for _, preset := range impl.Presets {
		for _, need := range preset.Requirements.OAuth {
			if need.Provider == provider {
				return need.Label
			}
		}
	}
	return ""
}

func presetUses(impl *dependencies.Implementation, env string) bool {
	for _, preset := range impl.Presets {
		if requirementsUse(preset.Requirements, env) {
			return true
		}
	}
	return false
}

func requirementsUse(requirements protocol.CredentialRequirements, env string) bool {
	return slices.Contains(envsOf(requirements), env)
}

func envsOf(requirements protocol.CredentialRequirements) []string {
	out := make([]string, 0, len(requirements.Secrets)+len(requirements.OAuth))
	for _, need := range requirements.Secrets {
		out = append(out, need.Env)
	}
	for _, need := range requirements.OAuth {
		out = append(out, need.Env)
	}
	return out
}

func containsOAuth(requirements protocol.CredentialRequirements, provider string) bool {
	for _, need := range requirements.OAuth {
		if need.Provider == provider {
			return true
		}
	}
	return false
}

// sameSecretNeeds compares needs by what a member could change: key,
// variable and optional, in any order.
func sameSecretNeeds(left, right []protocol.SecretNeed) bool {
	key := func(need protocol.SecretNeed) string {
		return need.Key + "\x00" + need.Env + "\x00" + fmt.Sprint(need.Optional != nil && *need.Optional)
	}
	return sameKeys(left, right, key)
}

func sameOAuthNeeds(left, right []protocol.OAuthNeed) bool {
	key := func(need protocol.OAuthNeed) string {
		scopes := append([]string{}, need.Scopes...)
		sort.Strings(scopes)
		return need.Provider + "\x00" + need.Env + "\x00" + strings.Join(scopes, " ") + "\x00" + fmt.Sprint(need.Optional != nil && *need.Optional)
	}
	return sameKeys(left, right, key)
}

func sameKeys[T any](left, right []T, key func(T) string) bool {
	a := make([]string, 0, len(left))
	for _, item := range left {
		a = append(a, key(item))
	}
	b := make([]string, 0, len(right))
	for _, item := range right {
		b = append(b, key(item))
	}
	sort.Strings(a)
	sort.Strings(b)
	return reflect.DeepEqual(a, b)
}
