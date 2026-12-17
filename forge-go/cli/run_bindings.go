package cli

import (
	"fmt"
	"net/url"
	"strings"
)

// runPreflight is the part of a launch preflight's answer a run reads.
type runPreflight struct {
	Status       string `json:"status"`
	Requirements []struct {
		Kind       string `json:"kind"`
		Label      string `json:"label"`
		Status     string `json:"status"`
		Optional   bool   `json:"optional"`
		Dependency *struct {
			Key          string   `json:"key"`
			ProvidedType string   `json:"provided_type"`
			Reasons      []string `json:"reasons"`
			Choices      []struct {
				DisplayName string `json:"display_name"`
			} `json:"choices"`
		} `json:"dependency"`
	} `json:"requirements"`
	// Profiles are the profiles the launch binds its agents' needs to.
	Profiles []string `json:"profiles"`
}

// checkRunNeeds asks the run's Forge what the blueprint's needs resolve to,
// by the steps any launch takes (dependency-defaults.md, "Which default
// applies"): bindings, then the organization's type defaults, then the
// system defaults the built-in implementations mark. It binds nothing. It
// returns the profiles the launch will use, and refuses a run with a need
// none of them covers, naming what could be bound to it.
func (r *GuildRuntime) checkRunNeeds(blueprintID, guildID, guildName string) ([]string, error) {
	var answer runPreflight
	request := map[string]any{"guild_id": guildID, "guild_name": guildName, "user_id": r.config.UserID, "org_id": r.config.OrgID}
	href := fmt.Sprintf("%s/catalog/blueprints/%s/guilds/preflight?organization_id=%s", r.rusticBase, url.PathEscape(blueprintID), url.QueryEscape(r.config.OrgID))
	if err := r.postJSON(href, request, &answer); err != nil {
		return nil, fmt.Errorf("check the guild's dependencies: %w", err)
	}
	var problems []string
	for _, requirement := range answer.Requirements {
		need := requirement.Dependency
		if requirement.Kind != "dependency" || need == nil {
			continue
		}
		problem := fmt.Sprintf("%s has no default", requirement.Label)
		if len(need.Reasons) > 0 {
			problem += " (" + strings.Join(need.Reasons, "; ") + ")"
		}
		var names []string
		for _, choice := range need.Choices {
			names = append(names, choice.DisplayName)
		}
		if len(names) > 0 {
			problem += "; it could use " + strings.Join(names, ", ")
		}
		problems = append(problems, problem)
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s. Bind a profile to each, for the organization (PUT /rustic/catalog/dependency-bindings), or give its type a default in %s", strings.Join(problems, "; "), "dependency-defaults.yaml")
	}
	return answer.Profiles, nil
}
