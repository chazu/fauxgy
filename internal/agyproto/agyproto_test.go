package agyproto

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("line %q is not one JSON object: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func TestWriterEvents(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.Init("deepseek-v4-pro")
	w.Text("")
	w.Text("thinking <b>out</b> loud\nsecond line")
	params := map[string]any{"CommandLine": "ax ssh t -- ls"}
	step := w.ToolStart(RunCommand, params)
	w.ToolEnd(step, RunCommand, params, CommandOutput(0, "a\nb\n"), "")
	w.Result("final", json.RawMessage(`{"complete":true}`))
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	got := lines(t, &buf)
	if len(got) != 5 {
		t.Fatalf("got %d lines, want 5: %s", len(got), buf.String())
	}
	if got[0]["event"] != "init" || got[0]["init"].(map[string]any)["model"] != "deepseek-v4-pro" {
		t.Errorf("init line = %v", got[0])
	}
	text := got[1]["step_update"].(map[string]any)
	if text["step_type"] != "agent_response" || text["text_delta"] != "thinking <b>out</b> loud\nsecond line" {
		t.Errorf("text line = %v", text)
	}
	start := got[2]["step_update"].(map[string]any)
	end := got[3]["step_update"].(map[string]any)
	if start["state"] != StateActive || end["state"] != StateDone || start["step_index"] != end["step_index"] {
		t.Errorf("tool lines = %v, %v", start, end)
	}
	info := end["tool_info"].(map[string]any)
	if info["name"] != RunCommand || info["parameters"].(map[string]any)["CommandLine"] != "ax ssh t -- ls" {
		t.Errorf("tool_info = %v", info)
	}
	if info["output"] != "Command exited with code 0.\nCommand output:\na\nb\n" {
		t.Errorf("output = %q", info["output"])
	}
	res := got[4]["result"].(map[string]any)
	if res["status"] != StatusSuccess || res["response"] != "final" {
		t.Errorf("result = %v", res)
	}
	if _, has := res["error"]; has {
		t.Errorf("a successful result must not carry an error field: %v", res)
	}
	if !reflect.DeepEqual(res["structured_output"], map[string]any{"complete": true}) {
		t.Errorf("structured_output = %v", res["structured_output"])
	}
	if !strings.Contains(buf.String(), "<b>out</b>") {
		t.Error("the writer escaped HTML characters")
	}
}

func TestWriterFailure(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	params := map[string]any{"CommandLine": "rm -rf /"}
	step := w.ToolStart(RunCommand, params)
	w.ToolEnd(step, RunCommand, params, "", "the program is not allowed")
	w.Failure("", "")
	got := lines(t, &buf)
	if s := got[1]["step_update"].(map[string]any); s["state"] != StateError {
		t.Errorf("failed tool state = %v", s["state"])
	}
	res := got[2]["result"].(map[string]any)
	if res["status"] != StatusError || res["error"] == "" || res["error"] == nil {
		t.Errorf("failure result = %v", res)
	}
}

func TestAllowedCommands(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{`{}`, nil},
		{`{"permissions":{"allow":["command(/Users/me/.ax/bin/ax)"]}}`, []string{"/Users/me/.ax/bin/ax"}},
		{`{"permissions":{"allow":["mcp(server/*)","command(ax)"," command( /bin/echo ) ","command()"]}}`, []string{"ax", "/bin/echo"}},
	}
	for _, tt := range tests {
		got, err := AllowedCommands(tt.in)
		if err != nil {
			t.Errorf("AllowedCommands(%q): %v", tt.in, err)
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("AllowedCommands(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if _, err := AllowedCommands(`{not json`); err == nil {
		t.Error("AllowedCommands accepted invalid JSON")
	}
}
