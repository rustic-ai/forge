package store

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
)

type RawJSON json.RawMessage

func (j *RawJSON) Scan(value interface{}) error {
	if value == nil {
		*j = nil
		return nil
	}
	switch v := value.(type) {
	case []byte:
		if len(v) == 0 {
			*j = nil
			return nil
		}
		buf := make([]byte, len(v))
		copy(buf, v)
		*j = RawJSON(buf)
		return nil
	case string:
		if v == "" {
			*j = nil
			return nil
		}
		*j = RawJSON([]byte(v))
		return nil
	default:
		return fmt.Errorf("expected []byte or string for RawJSON, got %T", value)
	}
}

func (j RawJSON) Value() (driver.Value, error) {
	if len(j) == 0 {
		return []byte("null"), nil
	}
	raw := json.RawMessage(j)
	if !json.Valid(raw) {
		return nil, fmt.Errorf("invalid RawJSON payload")
	}
	return []byte(raw), nil
}

func (j *JSONB) Scan(value interface{}) error {
	if value == nil {
		*j = JSONB{}
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return fmt.Errorf("expected []byte for JSONB, got %T", value)
	}
	result := JSONB{}
	if err := json.Unmarshal(bytes, &result); err != nil {
		return err
	}
	*j = result
	return nil
}

func (j JSONB) Value() (driver.Value, error) {
	if j == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(j)
}

func (j *JSONBList) Scan(value interface{}) error {
	if value == nil {
		*j = JSONBList{}
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return fmt.Errorf("expected []byte for JSONBList, got %T", value)
	}
	result := JSONBList{}
	if err := json.Unmarshal(bytes, &result); err != nil {
		return err
	}
	*j = result
	return nil
}

func (j JSONBList) Value() (driver.Value, error) {
	if j == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(j)
}

func (j *JSONBStringList) Scan(value interface{}) error {
	if value == nil {
		*j = JSONBStringList{}
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return fmt.Errorf("expected []byte for JSONBStringList, got %T", value)
	}
	result := JSONBStringList{}
	if err := json.Unmarshal(bytes, &result); err != nil {
		return err
	}
	*j = result
	return nil
}

func (j JSONBStringList) Value() (driver.Value, error) {
	if j == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(j)
}

// NullableJSON is a JSON document stored as SQL NULL when empty, and marshalled as the document
// itself (not as bytes).
type NullableJSON json.RawMessage

func (j *NullableJSON) Scan(value interface{}) error {
	var raw RawJSON
	if err := raw.Scan(value); err != nil {
		return err
	}
	if len(raw) == 0 || string(raw) == "null" {
		*j = nil
		return nil
	}
	*j = NullableJSON(raw)
	return nil
}

func (j NullableJSON) Value() (driver.Value, error) {
	if len(j) == 0 || string(j) == "null" {
		return nil, nil
	}
	if !json.Valid(j) {
		return nil, fmt.Errorf("invalid NullableJSON payload")
	}
	return []byte(j), nil
}

func (j NullableJSON) MarshalJSON() ([]byte, error) {
	if len(j) == 0 {
		return []byte("null"), nil
	}
	return []byte(j), nil
}

func (j *NullableJSON) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*j = nil
		return nil
	}
	*j = append((*j)[:0], data...)
	return nil
}

// IsNull reports whether no document is stored.
func (j NullableJSON) IsNull() bool {
	return len(j) == 0 || string(j) == "null"
}
