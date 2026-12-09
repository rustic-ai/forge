package api

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// Launch form annotations read by the layout.
const (
	fieldDisplayAnnotationKey = "x-rustic-field"
	launchLayoutAnnotationKey = "x-rustic-layout"
)

// LaunchSection is one group of the launch form's Customize view: the
// chat-wide fields, one agent's, or a section the app declares.
type LaunchSection struct {
	// Kind is "chat" for fields used by routes or by more than one agent,
	// "agent" for one agent's fields, and "section" for a section the app
	// declares in x-rustic-layout.sections.
	Kind string `json:"kind"`
	// ID is "chat", the agent's id, or the declared section's id.
	ID      string `json:"id"`
	AgentID string `json:"agent_id,omitempty"`
	// Title is the title the app gives the section in x-rustic-layout, or
	// the agent's name when it isn't a template. It is empty when the agent's
	// name is exactly one launch field and the app gives no title: Studio
	// then titles the section with that field's live value.
	Title string `json:"title,omitempty"`
	// TitleField is set when the agent's name is exactly one launch field.
	// Under a fixed title, its value leads the collapsed section's summary.
	TitleField  string `json:"title_field,omitempty"`
	Description string `json:"description,omitempty"`
	// Expanded is whether the section starts open.
	Expanded bool     `json:"expanded"`
	Fields   []string `json:"fields"`
}

type fieldDisplayAnnotation struct {
	Agent string `json:"agent"`
	// Section puts the field in a section the app declares.
	Section       string `json:"section"`
	Advanced      bool   `json:"advanced"`
	DifferentFrom string `json:"different_from"`
	DefaultFrom   string `json:"default_from"`
}

type launchLayoutAnnotation struct {
	Order     []string `json:"order"`
	Expanded  []string `json:"expanded"`
	Collapsed []string `json:"collapsed"`
	// Sections titles agents' sections ("First debater") and declares
	// sections of the app's own ("Research"), by id: an agent's id titles
	// its section, any other id declares a section.
	Sections []launchLayoutSection `json:"sections"`
}

type launchLayoutSection struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	// Fields orders the section's fields: these first, in this order.
	Fields []string `json:"fields"`
}

type layoutAgent struct {
	id, name, description string
	text                  string // the agent's spec as JSON
	nameAndPrompt         string // its name and default_system_prompt
}

// launchLayout groups a blueprint's launch fields for Customize. spec is the
// unrendered blueprint spec, with stable agent ids already assigned, so
// dependency targets match. A field goes to:
//  1. the declared section named by x-rustic-field.section;
//  2. its dependency target's agent, when it binds one agent (a
//     runtime-catalog field has none; one binding several is chat-wide
//     unless x-rustic-field.agent names one of them);
//  3. the agent named by x-rustic-field.agent;
//  4. the one agent whose spec uses {{field}}; a field used in routes, by
//     more than one agent, or nowhere is chat-wide.
func launchLayout(spec map[string]interface{}) []LaunchSection {
	schema, _ := spec["configuration_schema"].(map[string]interface{})
	properties, _ := schema["properties"].(map[string]interface{})
	if len(properties) == 0 {
		return nil
	}

	agents := layoutAgents(spec)
	agentIndex := map[string]int{}
	for i, agent := range agents {
		agentIndex[agent.id] = i
	}
	routesText := jsonText(spec["routes"])
	guildText := jsonText(map[string]interface{}{
		"properties":     spec["properties"],
		"dependency_map": spec["dependency_map"],
	})

	layout := launchLayoutOf(schema)
	declared := map[string]launchLayoutSection{} // declared section id -> section
	titles := map[string]launchLayoutSection{}   // agent id -> its title
	for _, section := range layout.Sections {
		if _, isAgent := agentIndex[section.ID]; isAgent {
			titles[section.ID] = section
		} else if section.ID != "" {
			declared[section.ID] = section
		}
	}

	owner := map[string]string{}      // field -> agent id ("" = chat-wide)
	inSection := map[string]string{}  // field -> declared section id
	isDependency := map[string]bool{} // field -> is a dependency field
	for _, field := range sortedKeys(properties) {
		property, _ := properties[field].(map[string]interface{})
		_, isDependency[field] = property[dependencyAnnotationKey]
		display := fieldDisplay(property)
		if _, known := declared[display.Section]; known && display.Section != "" {
			inSection[field] = display.Section
			continue
		}
		if isDependency[field] {
			if annotation, err := decodeDependencyAnnotation(property[dependencyAnnotationKey]); err == nil && annotation.Target.Kind != "runtime_catalog" {
				if targets := annotation.Target.Agents(); len(targets) == 1 {
					if _, known := agentIndex[targets[0]]; known {
						owner[field] = targets[0]
						continue
					}
				} else if len(targets) > 1 {
					// Chat-wide, unless x-rustic-field.agent places it.
					owner[field] = ""
					if _, known := agentIndex[display.Agent]; known {
						owner[field] = display.Agent
					}
					continue
				}
			}
		}
		if display.Agent != "" {
			if _, known := agentIndex[display.Agent]; known {
				owner[field] = display.Agent
				continue
			}
		}
		pattern := placeholderPattern(field)
		users := []string{}
		for _, agent := range agents {
			if pattern.MatchString(agent.text) {
				users = append(users, agent.id)
			}
		}
		if len(users) == 1 && !pattern.MatchString(routesText) && !pattern.MatchString(guildText) {
			owner[field] = users[0]
		} else {
			owner[field] = ""
		}
	}

	sections := []LaunchSection{}
	chat := LaunchSection{Kind: "chat", ID: "chat", Expanded: true, Fields: []string{}}
	byAgent := map[string]*LaunchSection{}
	for _, agent := range agents {
		section := LaunchSection{Kind: "agent", ID: agent.id, AgentID: agent.id, Title: agent.name, Description: agent.description, Fields: []string{}}
		if field, ok := soleNamePlaceholder(agent.name); ok {
			if _, isField := properties[field]; isField {
				section.TitleField = field
				section.Title = ""
			}
		} else if strings.Contains(agent.name, "{{") {
			// The dialog doesn't render templates.
			section.Title = ""
		}
		if title, ok := titles[agent.id]; ok {
			if title.Title != "" {
				section.Title = title.Title
			}
			if title.Description != "" {
				section.Description = title.Description
			}
		}
		byAgent[agent.id] = &section
	}
	byDeclared := map[string]*LaunchSection{}
	for _, declaredSection := range layout.Sections {
		if _, ok := declared[declaredSection.ID]; !ok || byDeclared[declaredSection.ID] != nil {
			continue
		}
		byDeclared[declaredSection.ID] = &LaunchSection{
			Kind: "section", ID: declaredSection.ID, Title: declaredSection.Title,
			Description: declaredSection.Description, Expanded: true, Fields: []string{},
		}
	}
	for _, field := range sortedKeys(properties) {
		if sectionID := inSection[field]; sectionID != "" {
			byDeclared[sectionID].Fields = append(byDeclared[sectionID].Fields, field)
		} else if agentID := owner[field]; agentID != "" {
			byAgent[agentID].Fields = append(byAgent[agentID].Fields, field)
		} else {
			chat.Fields = append(chat.Fields, field)
		}
	}

	// Within a section: the title field, the other settings, then dependencies.
	orderFields := func(section *LaunchSection) {
		rank := func(field string) int {
			switch {
			case field == section.TitleField:
				return 0
			case !isDependency[field]:
				return 1
			default:
				return 2
			}
		}
		sort.SliceStable(section.Fields, func(i, j int) bool {
			return rank(section.Fields[i]) < rank(section.Fields[j])
		})
		// Then the order the app gives, if any.
		var listed []string
		if title, ok := titles[section.ID]; ok {
			listed = title.Fields
		} else if declaredSection, ok := declared[section.ID]; ok {
			listed = declaredSection.Fields
		}
		if len(listed) > 0 {
			position := func(field string) int {
				for i, name := range listed {
					if name == field {
						return i
					}
				}
				return len(listed)
			}
			sort.SliceStable(section.Fields, func(i, j int) bool {
				return position(section.Fields[i]) < position(section.Fields[j])
			})
		}
	}
	orderFields(&chat)

	// Declared sections first, as the app lists them; their fields keep the
	// form's order: settings, then dependencies.
	for _, declaredSection := range layout.Sections {
		section := byDeclared[declaredSection.ID]
		if section == nil || len(section.Fields) == 0 {
			continue
		}
		byDeclared[declaredSection.ID] = nil
		orderFields(section)
		if contains(layout.Collapsed, section.ID) {
			section.Expanded = false
		}
		sections = append(sections, *section)
	}
	for _, agent := range agents {
		section := byAgent[agent.id]
		if len(section.Fields) == 0 {
			continue
		}
		orderFields(section)
		for _, field := range section.Fields {
			if placeholderPattern(field).MatchString(agent.nameAndPrompt) {
				section.Expanded = true
				break
			}
		}
		if contains(layout.Expanded, agent.id) {
			section.Expanded = true
		}
		if contains(layout.Collapsed, agent.id) {
			section.Expanded = false
		}
		sections = append(sections, *section)
	}
	if len(layout.Order) > 0 {
		position := func(id string) int {
			for i, ordered := range layout.Order {
				if ordered == id {
					return i
				}
			}
			return len(layout.Order)
		}
		sort.SliceStable(sections, func(i, j int) bool {
			return position(sections[i].ID) < position(sections[j].ID)
		})
	}

	if len(chat.Fields) > 0 {
		sections = append([]LaunchSection{chat}, sections...)
	}
	return sections
}

func layoutAgents(spec map[string]interface{}) []layoutAgent {
	rawAgents, _ := spec["agents"].([]interface{})
	agents := make([]layoutAgent, 0, len(rawAgents))
	for _, rawAgent := range rawAgents {
		agent, ok := rawAgent.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := agent["id"].(string)
		if id == "" {
			continue
		}
		name, _ := agent["name"].(string)
		description, _ := agent["description"].(string)
		prompt := ""
		if properties, ok := agent["properties"].(map[string]interface{}); ok {
			prompt, _ = properties["default_system_prompt"].(string)
		}
		agents = append(agents, layoutAgent{
			id: id, name: name, description: description,
			text:          jsonText(agent),
			nameAndPrompt: name + "\n" + prompt,
		})
	}
	return agents
}

func fieldDisplay(property map[string]interface{}) fieldDisplayAnnotation {
	var display fieldDisplayAnnotation
	if raw, ok := property[fieldDisplayAnnotationKey]; ok {
		if data, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(data, &display)
		}
	}
	return display
}

func launchLayoutOf(schema map[string]interface{}) launchLayoutAnnotation {
	var layout launchLayoutAnnotation
	if raw, ok := schema[launchLayoutAnnotationKey]; ok {
		if data, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(data, &layout)
		}
	}
	return layout
}

var namePlaceholderPattern = regexp.MustCompile(`^\s*\{\{\s*([A-Za-z0-9_.-]+)\s*\}\}\s*$`)

// soleNamePlaceholder returns the field when an agent's name is exactly one
// placeholder, such as '{{ actor_1 }}'.
func soleNamePlaceholder(name string) (string, bool) {
	match := namePlaceholderPattern.FindStringSubmatch(name)
	if match == nil {
		return "", false
	}
	return match[1], true
}

// placeholderPattern matches a mustache tag naming field: {{field}},
// {{{field}}}, {{&field}}, and a section's {{#field}}, {{^field}} or
// {{/field}}, with or without spaces.
func placeholderPattern(field string) *regexp.Regexp {
	return regexp.MustCompile(`\{\{\{?\s*[#^/&]?\s*` + regexp.QuoteMeta(field) + `\s*\}?\}\}`)
}

func jsonText(value interface{}) string {
	if value == nil {
		return ""
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false) // keep {{&field}} readable
	if err := encoder.Encode(value); err != nil {
		return ""
	}
	return buffer.String()
}

func sortedKeys(values map[string]interface{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if strings.EqualFold(candidate, value) {
			return true
		}
	}
	return false
}
