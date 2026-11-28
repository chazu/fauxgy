package jsonschema

import (
	"encoding/json"
	"strings"
	"testing"
)

// plannerSchema is the schema axo passes to its planner.
const plannerSchema = `{"type":"object","properties":{"title":{"type":"string"},"tasks":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"title":{"type":"string"},"goal":{"type":"string"},"depends_on":{"type":"array","items":{"type":"string"}}},"required":["id","title","goal"]}}},"required":["title","tasks"]}`

func check(t *testing.T, schema, doc string) error {
	t.Helper()
	s, err := Parse([]byte(schema))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var v any
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		t.Fatalf("test document: %v", err)
	}
	return s.Validate(v)
}

func TestValidatePlannerSchema(t *testing.T) {
	good := `{"title":"t","tasks":[{"id":"a","title":"A","goal":"g","depends_on":[]},{"id":"b","title":"B","goal":"g","depends_on":["a"],"extra":1}]}`
	if err := check(t, plannerSchema, good); err != nil {
		t.Errorf("valid plan refused: %v", err)
	}
	bad := []struct{ doc, want string }{
		{`[]`, "$ must be of type object"},
		{`{"tasks":[]}`, `missing the required property "title"`},
		{`{"title":"t","tasks":{}}`, "$.tasks must be of type array"},
		{`{"title":"t","tasks":[{"id":"a","title":"A"}]}`, `$.tasks[0] is missing the required property "goal"`},
		{`{"title":"t","tasks":[{"id":1,"title":"A","goal":"g"}]}`, "$.tasks[0].id must be of type string, but it is number"},
		{`{"title":"t","tasks":[{"id":"a","title":"A","goal":"g","depends_on":["a",2]}]}`, "$.tasks[0].depends_on[1]"},
	}
	for _, tt := range bad {
		err := check(t, plannerSchema, tt.doc)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Validate(%s) = %v, want an error with %q", tt.doc, err, tt.want)
		}
	}
}

func TestValidateKeywords(t *testing.T) {
	tests := []struct {
		schema, doc string
		ok          bool
	}{
		{`{"type":"integer"}`, `3`, true},
		{`{"type":"integer"}`, `3.5`, false},
		{`{"type":["string","null"]}`, `null`, true},
		{`{"type":["string","null"]}`, `1`, false},
		{`{"enum":["done","failed"]}`, `"done"`, true},
		{`{"enum":["done","failed"]}`, `"other"`, false},
		{`{"type":"object","properties":{"a":{"type":"boolean"}},"additionalProperties":false}`, `{"a":true}`, true},
		{`{"type":"object","properties":{"a":{"type":"boolean"}},"additionalProperties":false}`, `{"a":true,"b":1}`, false},
		{`{}`, `{"anything":[1,"x"]}`, true},
	}
	for _, tt := range tests {
		err := check(t, tt.schema, tt.doc)
		if (err == nil) != tt.ok {
			t.Errorf("schema %s, doc %s: err = %v, want ok = %v", tt.schema, tt.doc, err, tt.ok)
		}
	}
}

func TestParseRefusesBadSchema(t *testing.T) {
	if _, err := Parse([]byte(`{"type":5}`)); err == nil {
		t.Error("Parse accepted a numeric type")
	}
	if _, err := Parse([]byte(`not json`)); err == nil {
		t.Error("Parse accepted text that is not JSON")
	}
}
