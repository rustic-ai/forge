package api

import (
	"log/slog"
	"net/http"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// orgAppVersion is one organization's blueprint for an installed app version.
type orgAppVersion struct {
	AppID       string
	Version     string
	OrgID       string
	BlueprintID string
	Install     store.AppInstall
}

// listOrgAppVersions lists every organization's blueprint for every
// installed app version: the installing organization's and the ones other
// organizations added.
func listOrgAppVersions(s store.Store) ([]orgAppVersion, error) {
	installs, err := s.ListAppInstalls()
	if err != nil {
		return nil, err
	}
	var versions []orgAppVersion
	for _, install := range installs {
		versions = append(versions, orgAppVersion{
			AppID: install.AppID, Version: install.Version, OrgID: install.OrgID, BlueprintID: install.BlueprintID, Install: install,
		})
		rows, err := s.ListAppOrgBlueprints(install.AppID, install.Version)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			// What this organization approved, not the installing one; a
			// row recorded before approvals were falls back to the package.
			orgInstall := install
			orgInstall.ApprovedAccess = row.ApprovedAccess
			versions = append(versions, orgAppVersion{
				AppID: row.AppID, Version: row.Version, OrgID: row.OrgID, BlueprintID: row.BlueprintID, Install: orgInstall,
			})
		}
	}
	return versions, nil
}

// latestOrgAppVersions returns each organization's highest installed version
// of each app, keyed by organization and app id. Installs recorded before
// organizations were tracked have an empty organization.
func latestOrgAppVersions(versions []orgAppVersion) map[string]orgAppVersion {
	latest := map[string]orgAppVersion{}
	for _, version := range versions {
		key := version.OrgID + "\x00" + version.AppID
		if current, ok := latest[key]; !ok || app.CompareVersions(version.Version, current.Version) > 0 {
			latest[key] = version
		}
	}
	return latest
}

// latestAppVersionForOrg returns an organization's highest installed
// version of an app, or nil.
func latestAppVersionForOrg(s store.Store, orgID, appID string) (*orgAppVersion, error) {
	versions, err := listOrgAppVersions(s)
	if err != nil {
		return nil, err
	}
	var best *orgAppVersion
	for i := range versions {
		version := versions[i]
		if version.AppID != appID || (version.OrgID != orgID && version.OrgID != "") {
			continue
		}
		if best == nil || app.CompareVersions(version.Version, best.Version) > 0 {
			best = &version
		}
	}
	return best, nil
}

// orgBlueprintForVersion returns an organization's blueprint for an
// installed app version, or "".
func orgBlueprintForVersion(s store.Store, orgID, appID, appVersion string) (string, error) {
	versions, err := listOrgAppVersions(s)
	if err != nil {
		return "", err
	}
	fallback := ""
	for _, version := range versions {
		if version.AppID != appID || version.Version != appVersion {
			continue
		}
		if version.OrgID == orgID {
			return version.BlueprintID, nil
		}
		if version.OrgID == "" {
			fallback = version.BlueprintID
		}
	}
	return fallback, nil
}

// supersededBlueprints maps the blueprint of every app version that isn't
// its organization's latest to the latest version's blueprint.
func supersededBlueprints(s store.Store) (map[string]string, error) {
	versions, err := listOrgAppVersions(s)
	if err != nil {
		return nil, err
	}
	latest := latestOrgAppVersions(versions)
	superseded := map[string]string{}
	for _, version := range versions {
		newest := latest[version.OrgID+"\x00"+version.AppID]
		if newest.BlueprintID != "" && newest.Version != version.Version {
			superseded[version.BlueprintID] = newest.BlueprintID
		}
	}
	return superseded, nil
}

// withoutSupersededBlueprints leaves out the blueprints of app versions an
// organization has a newer version of: new chats use the latest version.
// Fetching a blueprint by id still works.
func withoutSupersededBlueprints(s store.Store, blueprints []store.Blueprint) []store.Blueprint {
	superseded, err := supersededBlueprints(s)
	if err != nil {
		slog.Warn("list blueprints: find superseded app versions", "error", err)
		return blueprints
	}
	if len(superseded) == 0 {
		return blueprints
	}
	kept := blueprints[:0]
	for _, blueprint := range blueprints {
		if _, old := superseded[blueprint.ID]; !old {
			kept = append(kept, blueprint)
		}
	}
	return kept
}

// replySupersededBlueprint refuses to launch an older app version's
// blueprint. It returns true when it replied.
func replySupersededBlueprint(w http.ResponseWriter, s store.Store, blueprintID string) bool {
	superseded, err := supersededBlueprints(s)
	if err != nil {
		return false
	}
	latest, old := superseded[blueprintID]
	if !old {
		return false
	}
	ReplyJSON(w, http.StatusConflict, map[string]interface{}{
		"detail":              "a newer version of this app is installed; new chats use it",
		"latest_blueprint_id": latest,
	})
	return true
}
