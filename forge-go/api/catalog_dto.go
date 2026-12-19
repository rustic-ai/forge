package api

import (
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/guild"
	"github.com/rustic-ai/forge/forge-go/guild/store"
)

type BlueprintCreateRequest struct {
	Name           string                  `json:"name"`
	Description    string                  `json:"description"`
	Exposure       store.BlueprintExposure `json:"exposure"`
	AuthorID       string                  `json:"author_id"`
	OrganizationID *string                 `json:"organization_id"`
	CategoryID     *string                 `json:"category_id"`
	Version        string                  `json:"version"`
	Icon           *string                 `json:"icon"`
	IntroMsg       *string                 `json:"intro_msg"`
	Spec           store.JSONB             `json:"spec"`
	Tags           []string                `json:"tags,omitempty"`
	Commands       []string                `json:"commands,omitempty"`
	StarterPrompts []string                `json:"starter_prompts,omitempty"`
	AgentIcons     map[string]string       `json:"agent_icons,omitempty"`
}

type BlueprintInfoResponse struct {
	ID             string                  `json:"id"`
	Name           string                  `json:"name"`
	Description    string                  `json:"description"`
	Version        string                  `json:"version"`
	Exposure       store.BlueprintExposure `json:"exposure"`
	AuthorID       string                  `json:"author_id"`
	CreatedAt      time.Time               `json:"created_at"`
	UpdatedAt      time.Time               `json:"updated_at"`
	Icon           *string                 `json:"icon"`
	OrganizationID *string                 `json:"organization_id"`
	CategoryID     *string                 `json:"category_id"`
	CategoryName   *string                 `json:"category_name"`
}

type AccessibleBlueprintResponse struct {
	BlueprintInfoResponse
	AccessOrganizationID *string `json:"access_organization_id"`
}

type BlueprintDetailsResponse struct {
	BlueprintInfoResponse
	Spec           store.JSONB `json:"spec"`
	Tags           []string    `json:"tags"`
	Commands       []string    `json:"commands"`
	StarterPrompts []string    `json:"starter_prompts"`
	IntroMsg       *string     `json:"intro_msg"`
	// LaunchQuestion and LaunchPresets come from the manifest of the app the
	// blueprint was installed from; other blueprints have none.
	LaunchQuestion string             `json:"launch_question,omitempty"`
	LaunchPresets  []app.LaunchPreset `json:"launch_presets,omitempty"`
	// LaunchLayout groups the launch form's fields for Customize.
	LaunchLayout []LaunchSection `json:"launch_layout,omitempty"`
	// AppID is the installed app the blueprint came from, whose own
	// defaults a launch's "Use this next time" saves.
	AppID string `json:"app_id,omitempty"`
	// CanServe says the blueprint can be launched as a service: it has a
	// gateway that takes requests from other guilds.
	CanServe bool `json:"can_serve,omitempty"`
}

type BlueprintCategoryResponse struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type BlueprintCategoryCreateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type TagResponse struct {
	ID        int       `json:"id"`
	Tag       string    `json:"tag"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type BlueprintReviewResponse struct {
	ID          string    `json:"id"`
	BlueprintID string    `json:"blueprint_id"`
	UserID      string    `json:"user_id"`
	Rating      int       `json:"rating"`
	Review      *string   `json:"review"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type BlueprintReviewsResponse struct {
	Reviews       []BlueprintReviewResponse `json:"reviews"`
	AverageRating float64                   `json:"average_rating"`
	TotalReviews  int                       `json:"total_reviews"`
}

type BlueprintReviewCreateRequest struct {
	Rating int     `json:"rating"`
	Review *string `json:"review"`
	UserID string  `json:"user_id"`
}

type LaunchGuildFromBlueprintRequest struct {
	GuildID       *string                `json:"guild_id"`
	GuildName     string                 `json:"guild_name"`
	UserID        string                 `json:"user_id"`
	OrgID         string                 `json:"org_id"`
	Description   *string                `json:"description"`
	Configuration map[string]interface{} `json:"configuration"`
	PreflightID   string                 `json:"preflight_id"`
	Fingerprint   string                 `json:"fingerprint"`
	PreparationID string                 `json:"preparation_id"`
	// LaunchPreset is the id of the preset the chat started from, if any.
	// It is recorded on the guild's app record and changes nothing else.
	LaunchPreset string `json:"launch_preset,omitempty"`
	// DependencyChoices are profiles chosen for this launch in its
	// requirements step, each for every need of a key and type, by someone
	// who may not set a default. Send the same ones at launch.
	DependencyChoices []guild.DependencyChoice `json:"dependency_choices,omitempty"`
	// AsService launches the app as a service, listed apart from chats,
	// which other apps' chats can use. Only an app that can serve may.
	AsService bool `json:"as_service,omitempty"`
	// ShareWithOrg shares the service with the whole organization, so every
	// member's chats can use it. Only with AsService, and only for a caller
	// holding org.services.share (service-at-install.md).
	ShareWithOrg bool `json:"share_with_org,omitempty"`
}

type AgentEntryResponse struct {
	QualifiedClassName string                 `json:"qualified_class_name"`
	AgentName          string                 `json:"agent_name"`
	AgentDoc           *string                `json:"agent_doc"`
	AgentPropsSchema   map[string]interface{} `json:"agent_props_schema"`
	MessageHandlers    map[string]interface{} `json:"message_handlers"`
	AgentDependencies  []AgentDependencyEntry `json:"agent_dependencies"`
}

type AgentNameWithIcon struct {
	AgentName string `json:"agent_name"`
	Icon      string `json:"icon"`
}

type BlueprintAgentsIconReqRes struct {
	AgentIcons []AgentNameWithIcon `json:"agent_icons"`
}
