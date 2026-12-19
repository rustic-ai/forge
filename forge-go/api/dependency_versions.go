package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// The checks for new versions (implementation-version-per-launch.md, "New
// versions"). A version of a profile's implementation stored after the
// profile was saved can be bound for a chat whose lock the saved version
// doesn't fit only once it passed the checks a profile move gets: the fit
// check for every installed app version it would serve, and the credential
// check. Each result is stored as a DependencyVersionCheck. A version that
// fails stays stored and is not chosen; the admin can still move the profile
// to it. A check that can't finish (the fit check ran out of time, a store
// error) records nothing and runs again.

// versionCheckEvery is how often the leader checks versions still waiting.
var versionCheckEvery = time.Minute

// versionChecksMu keeps one round of checks at a time.
var versionChecksMu sync.Mutex

// StartImplementationVersionChecks checks every version waiting for its
// checks now and then every versionCheckEvery until ctx ends. Like app
// upgrade recovery, only the leader runs them.
func (s *Server) StartImplementationVersionChecks(ctx context.Context) {
	go func() {
		if s.leads() {
			s.checkPendingVersions(ctx, "")
		}
		ticker := time.NewTicker(versionCheckEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if s.leads() {
					s.checkPendingVersions(ctx, "")
				}
			}
		}
	}()
}

// startVersionChecks checks an organization's waiting versions in the
// background, as soon as one is stored.
func (s *Server) startVersionChecks(orgID string) {
	if !s.leads() {
		return
	}
	go s.checkPendingVersions(context.Background(), orgID)
}

// checkPendingVersions checks the waiting versions of every profile of
// orgID, or of every organization when orgID is empty.
func (s *Server) checkPendingVersions(ctx context.Context, orgID string) {
	versionChecksMu.Lock()
	defer versionChecksMu.Unlock()
	orgs := []string{orgID}
	if orgID == "" {
		rows, err := s.store.ListAllDependencyProfiles()
		if err != nil {
			slog.Warn("version checks could not list dependency profiles", "error", err)
			return
		}
		orgs = nil
		for i := range rows {
			if id := strings.TrimSpace(rows[i].OrgID); id != "" && !containsString(orgs, id) {
				orgs = append(orgs, id)
			}
		}
	}
	for _, org := range orgs {
		if ctx.Err() != nil {
			return
		}
		catalog, err := dependencies.LoadCatalog(s.store, org)
		if err != nil {
			slog.Warn("version checks could not read dependency profiles", "org_id", org, "error", err)
			continue
		}
		for profileID := range catalog.Profiles {
			for _, ver := range catalog.PendingVersions(profileID) {
				s.checkVersion(ctx, org, profileID, ver)
			}
		}
	}
}

// checkVersion runs the checks for a new version of a profile's
// implementation and records the result.
func (s *Server) checkVersion(ctx context.Context, orgID, profileID, ver string) {
	// The checks run without the lock, which only the record takes: one
	// that finds the settings changed since it read them skips the record,
	// and the next round checks again (dependency-defaults.md, "Integrity").
	version, err := s.store.DependencyWriteVersion(orgID)
	if err != nil {
		slog.Error("version check couldn't read the organization's dependency settings", "org", orgID, "profile", profileID, "error", err)
		return
	}
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		slog.Warn("version check could not read dependency profiles", "org_id", orgID, "error", err)
		return
	}
	saved := catalog.Profiles[profileID]
	if saved == nil || !containsString(catalog.PendingVersions(profileID), ver) {
		return // the profile changed meanwhile
	}
	check := &store.DependencyVersionCheck{
		OrgID: orgID, ProfileID: profileID, ImplementationID: saved.ImplementationID, ImplementationVersion: ver,
	}
	record := func(state, problem string) {
		check.State, check.Problem, check.CheckedAt = state, problem, time.Now().UTC()
		commit, err := s.dependencyWrites.lock(s.store, orgID, version)
		if errors.Is(err, store.ErrDependencyWriteConflict) {
			slog.Info("version check not recorded: the organization's dependency settings changed meanwhile; the next round checks again",
				"org_id", orgID, "profile", profileID, "implementation_version", ver)
			return
		}
		if err != nil {
			slog.Error("version check couldn't lock the organization's dependency settings", "org", orgID, "profile", profileID, "error", err)
			return
		}
		err = s.store.SaveDependencyVersionCheck(check)
		if commitErr := commit(); err == nil {
			err = commitErr
		}
		if err != nil {
			slog.Warn("version check could not be recorded", "org_id", orgID, "profile", profileID, "implementation_version", ver, "error", err)
			return
		}
		slog.Info("implementation version checked", "org_id", orgID, "profile", profileID,
			"implementation_id", saved.ImplementationID, "implementation_version", ver, "state", state, "problem", problem)
	}
	if problem := catalog.VersionProblem(profileID, ver); problem != "" {
		record(store.VersionCheckFailed, problem)
		return
	}
	profile := catalog.ProfileAt(profileID, ver)
	if err := s.activateProfileOAuth(orgID, profileID, profile.Requirements); err != nil {
		record(store.VersionCheckFailed, err.Error())
		return
	}
	// The fit check, for the agents that would be bound to the version once
	// it passed.
	candidate := catalog.WithPassedVersion(profileID, ver)
	jobs, _, err := s.fitJobs(candidate, profileID, "", ver)
	if err != nil {
		slog.Warn("version check could not plan the fit check", "org_id", orgID, "profile", profileID, "implementation_version", ver, "error", err)
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, fitCheckTimeout)
	defer cancel()
	conflicts, timedOut := runFitJobs(checkCtx, jobs)
	switch {
	case timedOut:
		return // the environments keep building; the next round reuses them
	case len(conflicts) > 0:
		record(store.VersionCheckFailed, fitDetail(profileID, conflicts))
	default:
		record(store.VersionCheckPassed, "")
	}
}

// keepPendingVersions records, before a profile is saved, that the versions
// waiting for their checks still wait: the save resets when the profile was
// saved, which would otherwise make them usable unchecked.
func (s *Server) keepPendingVersions(orgID, profileID string) error {
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		return err
	}
	saved := catalog.Profiles[profileID]
	if saved == nil {
		return nil
	}
	for _, ver := range catalog.PendingVersions(profileID) {
		if err := s.store.SaveDependencyVersionCheck(&store.DependencyVersionCheck{
			OrgID: orgID, ProfileID: profileID, ImplementationID: saved.ImplementationID, ImplementationVersion: ver,
			State: store.VersionCheckPending,
		}); err != nil {
			return fmt.Errorf("record version %s waiting for its checks: %w", ver, err)
		}
	}
	return nil
}

// activateVersionsOAuth lets the OAuth manager request the scopes of every
// version a saved profile may be bound to besides its saved one (the
// credential check). A version the provider catalog refuses is recorded as
// failed, so it is never chosen.
func (s *Server) activateVersionsOAuth(orgID, profileID string) {
	if s.oauthManager == nil {
		return
	}
	catalog, err := dependencies.LoadCatalog(s.store, orgID)
	if err != nil {
		slog.Warn("could not read dependency profiles to activate OAuth", "org_id", orgID, "error", err)
		return
	}
	s.activateCatalogVersionsOAuth(catalog, profileID)
}

func (s *Server) activateCatalogVersionsOAuth(catalog *dependencies.Catalog, profileID string) {
	saved := catalog.Profiles[profileID]
	if saved == nil {
		return
	}
	for _, ver := range catalog.UsableVersions(profileID) {
		profile := catalog.ProfileAt(profileID, ver)
		if profile == nil {
			continue
		}
		if err := s.activateProfileOAuth(catalog.OrgID, profileID, profile.Requirements); err != nil {
			slog.Warn("an implementation version's OAuth requirements were refused; it is not chosen", "org_id", catalog.OrgID,
				"profile", profileID, "implementation_version", ver, "error", err)
			if err := s.store.SaveDependencyVersionCheck(&store.DependencyVersionCheck{
				OrgID: catalog.OrgID, ProfileID: profileID, ImplementationID: saved.ImplementationID, ImplementationVersion: ver,
				State: store.VersionCheckFailed, Problem: err.Error(),
			}); err != nil {
				slog.Warn("version check could not be recorded", "org_id", catalog.OrgID, "profile", profileID, "implementation_version", ver, "error", err)
			}
		}
	}
}

// activateAllVersionsOAuth activates, at startup, the OAuth requirements of
// every version a profile may be bound to besides its saved one.
func (s *Server) activateAllVersionsOAuth() {
	if s.oauthManager == nil || s.store == nil {
		return
	}
	rows, err := s.store.ListAllDependencyProfiles()
	if err != nil {
		slog.Warn("could not list dependency profiles to activate OAuth", "error", err)
		return
	}
	seen := map[string]bool{}
	for i := range rows {
		orgID := strings.TrimSpace(rows[i].OrgID)
		if orgID == "" || seen[orgID] {
			continue
		}
		seen[orgID] = true
		catalog, err := dependencies.LoadCatalog(s.store, orgID)
		if err != nil {
			slog.Warn("could not read dependency profiles to activate OAuth", "org_id", orgID, "error", err)
			continue
		}
		for profileID := range catalog.Profiles {
			s.activateCatalogVersionsOAuth(catalog, profileID)
		}
	}
}
