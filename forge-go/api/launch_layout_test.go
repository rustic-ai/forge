package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func layoutSpec(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var spec map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(raw), &spec))
	return spec
}

func modelField(agent string) string {
	return `{"type": "string", "x-rustic-profile": {"selection": "single",
		"required_type": "rustic_ai.core.guild.agent_ext.depends.llm.llm.LLM",
		"target": {"kind": "agent_dependency", "agent_id": "` + agent + `", "dependency_key": "llm"}}}`
}

// Shaped like Debate Club: names are fields, personas sit in sections of the
// prompts, and a fact checker no field reaches.
const debateLayoutSpec = `{
  "agents": [
    {"id": "actor_1_agent", "name": "{{ actor_1 }}", "description": "First debater",
     "properties": {"default_system_prompt": "You are {{actor_1}}.{{#actor_1_profile}} {{actor_1_profile}}{{/actor_1_profile}}"}},
    {"id": "actor_2_agent", "name": "{{ actor_2 }}", "description": "Second debater",
     "properties": {"default_system_prompt": "You are {{actor_2}}.{{#actor_2_profile}} {{actor_2_profile}}{{/actor_2_profile}}"}},
    {"id": "fact_checker", "name": "Fact Checker", "properties": {}}
  ],
  "routes": {"steps": [{"agent": {"name": "{{actor_1}}"}}]},
  "configuration": {"actor_1": "Futurist", "actor_2": "Philosopher"},
  "configuration_schema": {"type": "object", "properties": {
    "actor_1": {"type": "string", "x-rustic-field": {"agent": "actor_1_agent"}},
    "actor_2": {"type": "string", "x-rustic-field": {"agent": "actor_2_agent"}},
    "actor_1_profile": {"type": "string"},
    "actor_2_profile": {"type": "string"},
    "actor_1_agent_llm": ` + "MODEL1" + `,
    "actor_2_agent_llm": ` + "MODEL2" + `
  }}
}`

func TestLaunchLayoutGroupsDebateClubByDebater(t *testing.T) {
	raw := debateLayoutSpec
	raw = replaceAll(raw, "MODEL1", modelField("actor_1_agent"))
	raw = replaceAll(raw, "MODEL2", modelField("actor_2_agent"))
	sections := launchLayout(layoutSpec(t, raw))

	// No field is shared, so there is no chat section.
	require.Len(t, sections, 2)
	first := sections[0]
	require.Equal(t, "agent", first.Kind)
	require.Equal(t, "actor_1_agent", first.ID)
	require.Equal(t, "actor_1_agent", first.AgentID)
	require.Equal(t, "actor_1", first.TitleField)
	// Without a title from the app, Studio titles it with the live name.
	require.Empty(t, first.Title)
	require.True(t, first.Expanded)
	require.Equal(t, []string{"actor_1", "actor_1_profile", "actor_1_agent_llm"}, first.Fields)
	require.Equal(t, "actor_2_agent", sections[1].AgentID)
}

func TestLaunchLayoutTakesSectionTitlesFromTheApp(t *testing.T) {
	raw := debateLayoutSpec
	raw = replaceAll(raw, "MODEL1", modelField("actor_1_agent"))
	raw = replaceAll(raw, "MODEL2", modelField("actor_2_agent"))
	spec := layoutSpec(t, raw)
	schema := spec["configuration_schema"].(map[string]interface{})
	schema["x-rustic-layout"] = map[string]interface{}{"sections": []interface{}{
		map[string]interface{}{"id": "actor_1_agent", "title": "First debater"},
		map[string]interface{}{"id": "actor_2_agent", "title": "Second debater"},
	}}
	sections := launchLayout(spec)

	require.Len(t, sections, 2)
	require.Equal(t, "First debater", sections[0].Title)
	// The name still leads the collapsed summary.
	require.Equal(t, "actor_1", sections[0].TitleField)
	require.Equal(t, "Second debater", sections[1].Title)
}

func TestLaunchLayoutOrdersFieldsAsTheAppSays(t *testing.T) {
	raw := debateLayoutSpec
	raw = replaceAll(raw, "MODEL1", modelField("actor_1_agent"))
	raw = replaceAll(raw, "MODEL2", modelField("actor_2_agent"))
	spec := layoutSpec(t, raw)
	schema := spec["configuration_schema"].(map[string]interface{})
	schema["x-rustic-layout"] = map[string]interface{}{"sections": []interface{}{
		map[string]interface{}{"id": "actor_1_agent", "title": "First debater", "fields": []interface{}{"actor_1_agent_llm", "actor_1"}},
	}}
	sections := launchLayout(spec)
	require.Equal(t, []string{"actor_1_agent_llm", "actor_1", "actor_1_profile"}, sections[0].Fields)
	// The other debater keeps the default order.
	require.Equal(t, []string{"actor_2", "actor_2_profile", "actor_2_agent_llm"}, sections[1].Fields)
}

// Shaped like Scholar: focus fields in two agents' prompts, background agents
// with only a model, a field used by routes, and a layout order.
func TestLaunchLayoutScholarExpandsWhatTheUserShapes(t *testing.T) {
	raw := `{
  "agents": [
    {"id": "question_context_agent", "name": "Question Interpreter", "properties": {"default_system_prompt": "Interpret."}},
    {"id": "query_agent", "name": "Search Planner", "properties": {"default_system_prompt": "Plan.{{#search_focus}} {{search_focus}}{{/search_focus}}"}},
    {"id": "synthesis_agent", "name": "Research Analyst", "properties": {"default_system_prompt": "Answer.{{#answer_focus}} {{answer_focus}}{{/answer_focus}}"}},
    {"id": "splitter_agent", "name": "Splitter", "properties": {}}
  ],
  "routes": {"steps": [{"transformer": {"expression": "$attempts < {{max_research_attempts}}"}}]},
  "configuration_schema": {"type": "object",
    "x-rustic-layout": {"order": ["synthesis_agent", "query_agent"]},
    "properties": {
      "search_focus": {"type": "string"},
      "answer_focus": {"type": "string"},
      "max_research_attempts": {"type": "integer", "minimum": 1, "maximum": 5},
      "query_agent_llm": MQ,
      "synthesis_agent_llm": MS,
      "question_context_agent_llm": MC
  }}
}`
	raw = replaceAll(raw, "MQ", modelField("query_agent"))
	raw = replaceAll(raw, "MS", modelField("synthesis_agent"))
	raw = replaceAll(raw, "MC", modelField("question_context_agent"))
	sections := launchLayout(layoutSpec(t, raw))

	require.Len(t, sections, 4)
	require.Equal(t, "chat", sections[0].Kind)
	require.Equal(t, []string{"max_research_attempts"}, sections[0].Fields)

	require.Equal(t, "synthesis_agent", sections[1].AgentID)
	require.True(t, sections[1].Expanded)
	require.Equal(t, []string{"answer_focus", "synthesis_agent_llm"}, sections[1].Fields)
	require.Equal(t, "query_agent", sections[2].AgentID)
	require.True(t, sections[2].Expanded)
	require.Equal(t, "question_context_agent", sections[3].AgentID)
	require.False(t, sections[3].Expanded)
	require.Equal(t, "Question Interpreter", sections[3].Title)
}

// Shaped like Model Explorer: a runtime-catalog field used by both agents is
// chat-wide, and a field both agents use is chat-wide too.
func TestLaunchLayoutSharedAndRuntimeCatalogFieldsAreChatWide(t *testing.T) {
	raw := `{
  "agents": [
    {"id": "model-agent-1", "name": "{{model_1_name}}", "properties": {"default_system_prompt": "{{model_1_system_prompt}} {{shared_rule}}"}},
    {"id": "model-agent-2", "name": "{{model_2_name}}", "properties": {"default_system_prompt": "{{model_2_system_prompt}} {{shared_rule}}"}}
  ],
  "configuration_schema": {"type": "object", "properties": {
    "model_1_name": {"type": "string"}, "model_2_name": {"type": "string"},
    "model_1_system_prompt": {"type": "string"}, "model_2_system_prompt": {"type": "string"},
    "shared_rule": {"type": "string"},
    "dynamic_models": {"type": "array", "x-rustic-profile": {"selection": "multiple", "target": {"kind": "runtime_catalog", "catalog_key": "models"}}},
    "model_1": M1, "model_2": M2
  }}
}`
	raw = replaceAll(raw, "M1", modelField("model-agent-1"))
	raw = replaceAll(raw, "M2", modelField("model-agent-2"))
	sections := launchLayout(layoutSpec(t, raw))

	require.Equal(t, "chat", sections[0].Kind)
	require.Equal(t, []string{"shared_rule", "dynamic_models"}, sections[0].Fields)
	require.Equal(t, []string{"model_1_name", "model_1_system_prompt", "model_1"}, sections[1].Fields)
	require.Equal(t, "model_1_name", sections[1].TitleField)
}

// Shaped like Scout after its fixes: one model, expanded by the layout, and
// no chat section when nothing is shared.
func TestLaunchLayoutScoutExpandsByAnnotation(t *testing.T) {
	raw := `{
  "agents": [
    {"id": "research_manager", "name": "Researcher", "properties": {}},
    {"id": "serp_agent", "name": "Web Search", "properties": {}}
  ],
  "configuration_schema": {"type": "object",
    "x-rustic-layout": {"order": ["research_manager", "serp_agent"], "expanded": ["research_manager"]},
    "properties": {
      "research_manager_llm": MR,
      "serp_agent_search": {"type": "string", "x-rustic-profile": {"selection": "single", "required_type": "rustic_ai.serpapi.search.SearchProvider",
        "target": {"kind": "agent_dependency", "agent_id": "serp_agent", "dependency_key": "search"}}}
  }}
}`
	raw = replaceAll(raw, "MR", modelField("research_manager"))
	sections := launchLayout(layoutSpec(t, raw))

	require.Len(t, sections, 2)
	require.Equal(t, "research_manager", sections[0].AgentID)
	require.True(t, sections[0].Expanded)
	require.Equal(t, "serp_agent", sections[1].AgentID)
	require.False(t, sections[1].Expanded)
}

// Shaped like Scholar after the review: the app gathers settings of several
// agents into a section of its own, and one memory field binds two agents.
func TestLaunchLayoutDeclaredSectionsAndSharedFields(t *testing.T) {
	raw := `{
  "agents": [
    {"id": "memory_agent", "name": "Knowledge Base", "properties": {}},
    {"id": "serp_agent", "name": "Web Search", "properties": {}},
    {"id": "synthesis_agent", "name": "Research Analyst", "properties": {"default_system_prompt": "Answer.{{answer_focus}}"}},
    {"id": "reader", "name": "Reader", "properties": {}}
  ],
  "routes": {"steps": [{"transformer": {"expression": "$attempts < {{max_research_attempts}}"}}]},
  "configuration_schema": {"type": "object",
    "x-rustic-layout": {"sections": [{"id": "research", "title": "Research"}]},
    "properties": {
      "max_research_attempts": {"type": "integer", "minimum": 1, "maximum": 5, "x-rustic-field": {"section": "research"}},
      "memory": {"type": "string", "x-rustic-field": {"section": "research"}, "x-rustic-profile": {"selection": "single", "required_type": "x.Memory",
        "target": {"kind": "agent_dependency", "agent_ids": ["memory_agent", "reader"], "dependency_key": "uniko"}}},
      "placed_memory": {"type": "string", "x-rustic-field": {"agent": "reader"}, "x-rustic-profile": {"selection": "single", "required_type": "x.Memory",
        "target": {"kind": "agent_dependency", "agent_ids": ["memory_agent", "reader"], "dependency_key": "third"}}},
      "shared_memory": {"type": "string", "x-rustic-profile": {"selection": "single", "required_type": "x.Memory",
        "target": {"kind": "agent_dependency", "agent_ids": ["memory_agent", "reader"], "dependency_key": "other"}}},
      "serp_agent_search": {"type": "string", "x-rustic-field": {"section": "research"}, "x-rustic-profile": {"selection": "single", "required_type": "x.Search",
        "target": {"kind": "agent_dependency", "agent_id": "serp_agent", "dependency_key": "search"}}},
      "answer_focus": {"type": "string"},
      "synthesis_agent_llm": MS
  }}
}`
	raw = replaceAll(raw, "MS", modelField("synthesis_agent"))
	sections := launchLayout(layoutSpec(t, raw))

	require.Len(t, sections, 4)
	require.Equal(t, "reader", sections[3].ID)
	require.Equal(t, []string{"placed_memory"}, sections[3].Fields)
	// A field binding several agents, with no section of its own, is chat-wide.
	require.Equal(t, "chat", sections[0].Kind)
	require.Equal(t, []string{"shared_memory"}, sections[0].Fields)
	require.Equal(t, "section", sections[1].Kind)
	require.Equal(t, "research", sections[1].ID)
	require.Equal(t, "Research", sections[1].Title)
	require.True(t, sections[1].Expanded)
	require.Equal(t, []string{"max_research_attempts", "memory", "serp_agent_search"}, sections[1].Fields)
	require.Equal(t, "synthesis_agent", sections[2].ID)
	require.Equal(t, []string{"answer_focus", "synthesis_agent_llm"}, sections[2].Fields)
}

func TestLaunchLayoutWithoutFields(t *testing.T) {
	require.Nil(t, launchLayout(map[string]interface{}{"agents": []interface{}{}}))
}

func replaceAll(s, old, replacement string) string {
	return strings.ReplaceAll(s, old, replacement)
}
