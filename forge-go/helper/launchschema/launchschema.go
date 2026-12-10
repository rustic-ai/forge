// Package launchschema validates launch configurations against a launch
// form's JSON schema. Forge's API and the app packager share it.
package launchschema

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Validate checks data against schema.
func Validate(schema map[string]interface{}, data map[string]interface{}) error {
	schemaBytes, err := json.Marshal(schema)
	if err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	c := jsonschema.NewCompiler()
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaBytes))
	if err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	if err := c.AddResource("schema.json", schemaDoc); err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	sch, err := c.Compile("schema.json")
	if err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	// The validator wants JSON values: numbers as float64 or json.Number.
	var normalized interface{}
	if encoded, err := json.Marshal(data); err == nil {
		_ = json.Unmarshal(encoded, &normalized)
	}
	return sch.Validate(normalized)
}

// WithoutRequired is schema with the named top-level fields made optional,
// or every field when none is named.
func WithoutRequired(schema map[string]interface{}, fields ...string) map[string]interface{} {
	required, ok := schema["required"]
	if !ok {
		return schema
	}
	optional := make(map[string]interface{}, len(schema))
	for key, value := range schema {
		if key != "required" {
			optional[key] = value
		}
	}
	if len(fields) == 0 {
		return optional
	}
	drop := map[string]bool{}
	for _, field := range fields {
		drop[field] = true
	}
	var kept []interface{}
	if list, ok := required.([]interface{}); ok {
		for _, name := range list {
			if text, _ := name.(string); !drop[text] {
				kept = append(kept, name)
			}
		}
	}
	if len(kept) > 0 {
		optional["required"] = kept
	}
	return optional
}
