package api

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/scheduler"
)

type dependencyCatalogMetadata struct {
	DisplayName  string
	Description  string
	Provider     string
	Capabilities []string
	Aliases      []string
}

// configuredDependencyProfile is a stored profile as the launch and
// credential code reads it.
type configuredDependencyProfile struct {
	ClassName    string
	ProvidedType string
	Properties   map[string]interface{}
	Catalog      dependencyCatalogMetadata
	Requirements protocol.CredentialRequirements
}

func (p configuredDependencyProfile) runtimeSpec() protocol.DependencySpec {
	return protocol.DependencySpec{ClassName: p.ClassName, ProvidedType: p.ProvidedType, Properties: p.Properties}
}

func (p configuredDependencyProfile) availability(key string) DependencyAvailability {
	if scheduler.GlobalNodeRegistry.AnyHealthyNodeReadyFor([]string{key}) || len(scheduler.GlobalNodeRegistry.ListHealthy()) == 0 {
		return DependencyAvailability{Status: "ready", Reasons: []string{}}
	}
	return DependencyAvailability{Status: "unavailable", Reasons: []string{"profile is not configured on any eligible node"}}
}

func (p configuredDependencyProfile) publicEntry(key string) ConfiguredDependencyEntry {
	displayName := strings.TrimSpace(p.Catalog.DisplayName)
	if displayName == "" {
		displayName = key
	}
	return ConfiguredDependencyEntry{
		Key:          key,
		DisplayName:  displayName,
		Description:  p.Catalog.Description,
		ProvidedType: p.ProvidedType,
		Provider:     p.Catalog.Provider,
		Capabilities: append([]string{}, p.Catalog.Capabilities...),
		Aliases:      append([]string{}, p.Catalog.Aliases...),
		Availability: p.availability(key),
	}
}

// profileSource names the dependency profiles a request sees: an
// organization's, from the store. It reads them once; copies share what was
// read.
type profileSource struct {
	db    store.DependencyStore
	orgID string
	read  *profileRead
}

type profileRead struct {
	once     sync.Once
	profiles map[string]configuredDependencyProfile
	err      error
}

func newProfileSource(db store.DependencyStore, orgID string) profileSource {
	return profileSource{db: db, orgID: orgID, read: &profileRead{}}
}

// load reads the organization's profiles. A profile whose implementation is
// missing is left out, so one broken profile doesn't hide the others. The
// map is shared by every load of the source: don't change it.
func (src profileSource) load() (map[string]configuredDependencyProfile, error) {
	if src.read == nil {
		return loadOrgProfiles(src.db, src.orgID)
	}
	src.read.once.Do(func() {
		src.read.profiles, src.read.err = loadOrgProfiles(src.db, src.orgID)
	})
	return src.read.profiles, src.read.err
}

func loadOrgProfiles(db store.DependencyStore, orgID string) (map[string]configuredDependencyProfile, error) {
	profiles := map[string]configuredDependencyProfile{}
	if db == nil || strings.TrimSpace(orgID) == "" {
		return profiles, nil
	}
	catalog, err := dependencies.LoadCatalog(db, orgID)
	if err != nil {
		return nil, fmt.Errorf("load dependency profiles: %w", err)
	}
	for id, profile := range catalog.Profiles {
		profiles[id] = configuredFromProfile(profile)
	}
	return profiles, nil
}

func configuredFromProfile(profile *dependencies.Profile) configuredDependencyProfile {
	properties := profile.Properties
	if properties == nil {
		properties = map[string]interface{}{}
	}
	return configuredDependencyProfile{
		ClassName:    profile.ClassName,
		ProvidedType: profile.ProvidedType,
		Properties:   properties,
		Catalog: dependencyCatalogMetadata{
			DisplayName:  profile.DisplayName,
			Description:  profile.Description,
			Provider:     profile.Provider,
			Capabilities: append([]string{}, profile.Capabilities...),
			Aliases:      append([]string{}, profile.Aliases...),
		},
		Requirements: profile.Requirements,
	}
}

func safeConfiguredDependencyEntries(source profileSource, providedType, capability string, includeUnavailable bool) ([]ConfiguredDependencyEntry, error) {
	profiles, err := source.load()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(profiles))
	for key, profile := range profiles {
		if providedType != "" && profile.ProvidedType != providedType {
			continue
		}
		if !includeUnavailable && profile.availability(key).Status != "ready" {
			continue
		}
		if capability != "" && !containsFold(profile.Catalog.Capabilities, capability) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]ConfiguredDependencyEntry, 0, len(keys))
	for _, key := range keys {
		out = append(out, profiles[key].publicEntry(key))
	}
	return out, nil
}

// AllDependencyProfiles is what a node reports as ready: profiles live in
// the server's store, and every node can run any of them.
const AllDependencyProfiles = scheduler.AllDependencyProfiles

func containsFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

// allStoredProfiles reads every organization's profiles, keyed
// "<org>/<profile>", for checks across them.
func allStoredProfiles(db store.Store) (map[string]configuredDependencyProfile, error) {
	out := map[string]configuredDependencyProfile{}
	if db == nil {
		return out, nil
	}
	rows, err := db.ListAllDependencyProfiles()
	if err != nil {
		return nil, fmt.Errorf("load dependency profiles: %w", err)
	}
	// One catalog read per organization. A profile whose implementation is
	// gone can't be used, but it shouldn't stop the server: the catalog
	// leaves it out.
	seen := map[string]bool{}
	for i := range rows {
		orgID := rows[i].OrgID
		if seen[orgID] || strings.TrimSpace(orgID) == "" {
			continue
		}
		seen[orgID] = true
		profiles, err := loadOrgProfiles(db, orgID)
		if err != nil {
			return nil, err
		}
		for id, profile := range profiles {
			out[orgID+"/"+id] = profile
		}
	}
	return out, nil
}

// dependencyOrgID is the organization a request reads profiles for: the one
// it names, else the local identity's.
func (s *Server) dependencyOrgID(r *http.Request) string {
	if org := requestOrgID(r); org != "" {
		return org
	}
	if s.localUI != nil {
		return s.localUI.org.ID
	}
	return ""
}

// launchBindingOrg is the organization whose bindings decide a launch
// form's default profiles: the front end's effective organization, else
// the one the request names, else the local UI's.
func (s *Server) launchBindingOrg(r *http.Request) string {
	if org := requestBindingOrg(r); org != "" {
		return org
	}
	return s.dependencyOrgID(r)
}

// requestOrgID is the organization a request names in its query
// (organization_id or org_id).
func requestOrgID(r *http.Request) string {
	if org := strings.TrimSpace(r.URL.Query().Get("organization_id")); org != "" {
		return org
	}
	return strings.TrimSpace(r.URL.Query().Get("org_id"))
}
