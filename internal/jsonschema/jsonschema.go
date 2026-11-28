// Package jsonschema checks a JSON value against a small part of JSON Schema.
//
// It covers what axo's schemas use: type, properties, required, items, enum
// and additionalProperties set to false. It ignores every other keyword.
package jsonschema

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
)

// Schema is one parsed schema node.
type Schema struct {
	Type       types              `json:"type"`
	Properties map[string]*Schema `json:"properties"`
	Required   []string           `json:"required"`
	Items      *Schema            `json:"items"`
	Enum       []any              `json:"enum"`
	Additional *additional        `json:"additionalProperties"`
}

// types holds the "type" keyword, which is one name or a list of names.
type types []string

func (t *types) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		*t = types{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return fmt.Errorf("type must be a string or a list of strings")
	}
	*t = many
	return nil
}

// additional holds "additionalProperties". Only the boolean form is used.
type additional struct {
	set     bool
	allowed bool
}

func (a *additional) UnmarshalJSON(data []byte) error {
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		a.set, a.allowed = true, b
	}
	return nil
}

// Parse reads a schema document.
func Parse(data []byte) (*Schema, error) {
	var s Schema
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parsing the JSON schema: %w", err)
	}
	return &s, nil
}

// Validate reports the first place where value does not fit the schema.
// value is the result of json.Unmarshal into an any.
func (s *Schema) Validate(value any) error {
	return s.validate(value, "$")
}

func (s *Schema) validate(v any, path string) error {
	if s == nil {
		return nil
	}
	if len(s.Type) > 0 {
		ok := false
		for _, t := range s.Type {
			if hasType(v, t) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("%s must be of type %s, but it is %s", path, strings.Join(s.Type, " or "), typeName(v))
		}
	}
	if len(s.Enum) > 0 {
		found := false
		for _, e := range s.Enum {
			if reflect.DeepEqual(e, v) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s is not one of the allowed values", path)
		}
	}
	switch val := v.(type) {
	case map[string]any:
		for _, name := range s.Required {
			if _, ok := val[name]; !ok {
				return fmt.Errorf("%s is missing the required property %q", path, name)
			}
		}
		names := make([]string, 0, len(val))
		for name := range val {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			sub, known := s.Properties[name]
			if !known {
				if s.Additional != nil && s.Additional.set && !s.Additional.allowed {
					return fmt.Errorf("%s has the unknown property %q", path, name)
				}
				continue
			}
			if err := sub.validate(val[name], path+"."+name); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := s.Items.validate(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasType(v any, t string) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == math.Trunc(f)
	}
	return false
}

func typeName(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		return "number"
	case nil:
		return "null"
	}
	return fmt.Sprintf("%T", v)
}
