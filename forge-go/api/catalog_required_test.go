package api

import (
	"strings"
	"testing"
)

// A blueprint's configuration holds launch defaults; a required field the
// person fills in at launch has none, and the blueprint is still stored.
func TestBlueprintConfigurationMayLackRequiredLaunchFields(t *testing.T) {
	spec := func(cfg map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{
			"configuration_schema": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"project":  map[string]interface{}{"type": "string", "minLength": 1},
					"location": map[string]interface{}{"type": "string", "default": "us-central1"},
				},
				"required": []interface{}{"project", "location"},
			},
			"configuration": cfg,
		}
	}
	if err := validateBlueprintSpecForCreate(spec(map[string]interface{}{"location": "us-central1"}), nil, nil); err != nil {
		t.Fatalf("a blueprint without a default for a required launch field was refused: %v", err)
	}
	err := validateBlueprintSpecForCreate(spec(map[string]interface{}{"location": 3}), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "configuration and/or schema invalid") {
		t.Fatalf("a default of the wrong type was accepted: %v", err)
	}

	// The launch still requires the field.
	if err := validateAgainstSchema(spec(nil)["configuration_schema"].(map[string]interface{}),
		map[string]interface{}{"location": "us-central1"}); err == nil {
		t.Fatal("a launch without a required field passed")
	}
}
