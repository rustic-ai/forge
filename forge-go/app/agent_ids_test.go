package app

import (
	"strings"
	"testing"
)

func TestDroppedFieldAgentsWarnsOfTargetsThatLoseTheirID(t *testing.T) {
	field := func(target map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"x-rustic-profile": map[string]interface{}{"target": target}}
	}
	previous := &Package{Manifest: Manifest{Version: "1.0.0"}, Blueprint: BlueprintDoc{Spec: map[string]interface{}{
		"agents": []interface{}{map[string]interface{}{"id": "chairman"}, map[string]interface{}{"id": "member_1"}},
		"configuration_schema": map[string]interface{}{"properties": map[string]interface{}{
			"chair": field(map[string]interface{}{"kind": "agent_dependency", "agent_id": "chairman", "dependency_key": "llm"}),
			"all":   field(map[string]interface{}{"kind": "agent_dependency", "agent_ids": []interface{}{"chairman", "member_1"}, "dependency_key": "llm"}),
		}},
	}}}
	next := &Package{Blueprint: BlueprintDoc{Spec: map[string]interface{}{
		"agents": []interface{}{map[string]interface{}{"name": "Chair"}, map[string]interface{}{"id": "member_1"}},
	}}}
	warnings := DroppedFieldAgents(previous, next)
	if len(warnings) != 1 || !strings.Contains(warnings[0], `agent "chairman", which launch field all, chair of 1.0.0 targets`) {
		t.Fatalf("warnings = %v", warnings)
	}
	if got := DroppedFieldAgents(previous, previous); len(got) != 0 {
		t.Fatalf("same version: %v", got)
	}
}
