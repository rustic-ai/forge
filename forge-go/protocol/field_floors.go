package protocol

import (
	"reflect"
	"sort"
	"strings"

	"github.com/rustic-ai/forge/forge-go/version"
)

// Core floors (compatibility-policy.md, "Message and spec fields").
//
// Forge's bridge decodes every agent message into Message and encodes it
// again, and an older core refuses a message carrying a field it doesn't
// know. So every new message or spec field is written only when set
// (omitempty), and the table below names the rusticai-core version that reads
// it. PlatformRequirements requires the highest of them. The package fields'
// table, keyed by Forge version, is app.PackageFieldFloors.
// TestFrozenMessageFields fails when a field is added to Message, AgentSpec,
// GuildSpec or the structs they contain without omitempty and an entry here.

// CoreFieldFloors maps a message or spec field, "<Struct>.<json name>", to the
// rusticai-core version that reads it.
var CoreFieldFloors = map[string]string{
	// An older core ignores reply_expected (GuildStackEntry takes pydantic's
	// default, extra="ignore"), and only a core that marks requests writes it,
	// so it doesn't raise the floor.
	"GuildStackEntry.reply_expected": "1.5.7",
	"Message.presentation":           "1.5.7",
	"MessageRoutable.presentation":   "1.5.7",
	"RoutingRule.presentation":       "1.5.7",
}

// MaxCoreFieldFloor is the highest floor in the table: the oldest
// rusticai-core that reads every message and spec field Forge writes.
func MaxCoreFieldFloor() string {
	floor := ""
	for _, need := range CoreFieldFloors {
		if floor == "" || version.CompareVersions(need, floor) > 0 {
			floor = need
		}
	}
	return floor
}

// MessageField is one JSON field of a protocol struct.
type MessageField struct {
	Name      string // "<Struct>.<json name>"
	OmitEmpty bool
}

// MessageFields lists the JSON fields of Message, MessageRoutable, AgentSpec,
// GuildSpec and every protocol struct they contain, sorted by name.
func MessageFields() []MessageField {
	seen := map[reflect.Type]bool{}
	var out []MessageField
	for _, root := range []reflect.Type{
		reflect.TypeOf(Message{}), reflect.TypeOf(MessageRoutable{}),
		reflect.TypeOf(AgentSpec{}), reflect.TypeOf(GuildSpec{}),
	} {
		walkMessageFields(root, seen, &out)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func walkMessageFields(t reflect.Type, seen map[reflect.Type]bool, out *[]MessageField) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t.PkgPath() != reflect.TypeOf(Message{}).PkgPath() || seen[t] {
		return
	}
	seen[t] = true
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		raw, ok := field.Tag.Lookup("json")
		if raw == "-" {
			continue
		}
		parts := strings.Split(raw, ",")
		if field.Anonymous && (!ok || parts[0] == "") {
			walkMessageFields(field.Type, seen, out)
			continue
		}
		name := field.Name
		if ok && parts[0] != "" {
			name = parts[0]
		}
		omit := false
		for _, option := range parts[1:] {
			if option == "omitempty" || option == "omitzero" {
				omit = true
			}
		}
		*out = append(*out, MessageField{Name: t.Name() + "." + name, OmitEmpty: omit})
		walkMessageFields(field.Type, seen, out)
	}
}
