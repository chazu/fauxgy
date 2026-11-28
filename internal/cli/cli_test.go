package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAPI is a DeepSeek stand-in that returns scripted messages in order.
type fakeAPI struct {
	t        *testing.T
	messages []string // each is the JSON of an assistant message
	requests []map[string]any
	srv      *httptest.Server
}

func newFakeAPI(t *testing.T, messages ...string) *fakeAPI {
	f := &fakeAPI{t: t, messages: messages}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(data, &req); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		f.requests = append(f.requests, req)
		if len(f.messages) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"fakeAPI: no reply left"}}`)
			return
		}
		msg := f.messages[0]
		f.messages = f.messages[1:]
		finish := "stop"
		if strings.Contains(msg, `"tool_calls"`) {
			finish = "tool_calls"
		}
		_, _ = io.WriteString(w, `{"model":"deepseek-v4-pro","choices":[{"finish_reason":"`+finish+`","message":`+msg+`}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) env(extra ...string) []string {
	return append([]string{"DEEPSEEK_API_KEY=sk-test", "DEEPSEEK_BASE_URL=" + f.srv.URL}, extra...)
}

func toolCallMessage(id, commandLine string) string {
	args, _ := json.Marshal(map[string]any{"CommandLine": commandLine, "BypassSandbox": true})
	msg, _ := json.Marshal(map[string]any{
		"role": "assistant", "content": "", "reasoning_content": "run it",
		"tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "run_command", "arguments": string(args)}}},
	})
	return string(msg)
}

func textMessage(content string) string {
	msg, _ := json.Marshal(map[string]any{"role": "assistant", "content": content, "reasoning_content": "answer"})
	return string(msg)
}

func events(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdout line %q is not JSON: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// axoWorkerArgs is the argument list that axo builds for a worker.
func axoWorkerArgs(allow, prompt string) []string {
	return []string{
		"--output-format", "stream-json", "--disable-slash-commands",
		"--settings", `{"permissions":{"allow":["command(` + allow + `)"]}}`,
		"--model", "hydrogen-l-tf-medium",
		"-p", prompt,
	}
}

func TestWorkerCallRunsAllowedCommand(t *testing.T) {
	api := newFakeAPI(t,
		toolCallMessage("c1", "/bin/echo -a default ssh task-1 -- sh -lc 'cd /workspace && ls'"),
		textMessage("All good.\n\n```json\n{\"status\": \"done\", \"summary\": \"listed\", \"details\": \"ok\", \"patch\": \"\"}\n```"),
	)
	var stdout, stderr bytes.Buffer
	code := Run(axoWorkerArgs("/bin/echo", "# AX Orchestrator: Worker\n\nlist the files"), api.env(), &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("exit code %d, stderr %q, stdout %s", code, stderr.String(), stdout.String())
	}
	ev := events(t, stdout.String())
	if len(ev) != 5 {
		t.Fatalf("got %d events, want init, tool start, tool end, text, result:\n%s", len(ev), stdout.String())
	}
	if ev[0]["event"] != "init" || ev[0]["init"].(map[string]any)["model"] != "deepseek-v4-pro" {
		t.Errorf("init = %v", ev[0])
	}
	end := ev[2]["step_update"].(map[string]any)
	info := end["tool_info"].(map[string]any)
	wantOut := "Command exited with code 0.\nCommand output:\n-a default ssh task-1 -- sh -lc cd /workspace && ls\n"
	if end["state"] != "DONE" || end["tool_name"] != "run_command" || info["output"] != wantOut {
		t.Errorf("tool end = %v", end)
	}
	res := ev[4]["result"].(map[string]any)
	if res["status"] != "SUCCESS" || !strings.Contains(res["response"].(string), `"status": "done"`) {
		t.Errorf("result = %v", res)
	}
	if _, has := res["structured_output"]; has {
		t.Errorf("a call with no schema must not return structured_output: %v", res)
	}

	if api.requests[0]["model"] != "deepseek-v4-pro" {
		t.Errorf("model sent = %v, want the DeepSeek default for an agy model name", api.requests[0]["model"])
	}
	second := api.requests[1]["messages"].([]any)
	assistant := second[2].(map[string]any)
	if assistant["reasoning_content"] != "run it" {
		t.Errorf("the second request lost reasoning_content: %v", assistant)
	}
	if tool := second[3].(map[string]any); tool["role"] != "tool" || tool["tool_call_id"] != "c1" || tool["content"] != wantOut {
		t.Errorf("tool message = %v", tool)
	}
}

func TestWorkerCallRefusesOtherPrograms(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	api := newFakeAPI(t,
		toolCallMessage("c1", "/usr/bin/touch "+marker),
		toolCallMessage("c2", "/bin/echo hi; /usr/bin/touch "+marker),
		textMessage("could not do it"),
	)
	var stdout, stderr bytes.Buffer
	if code := Run(axoWorkerArgs("/bin/echo", "do it"), api.env(), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s %s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a program that is not allowed ran")
	}
	ev := events(t, stdout.String())
	first := ev[2]["step_update"].(map[string]any)
	if first["state"] != "ERROR" || !strings.Contains(first["tool_info"].(map[string]any)["error"].(string), "not allowed") {
		t.Errorf("refused tool event = %v", first)
	}
	second := ev[4]["step_update"].(map[string]any)
	if second["state"] != "ERROR" || !strings.Contains(second["tool_info"].(map[string]any)["error"].(string), "shell operator") {
		t.Errorf("refused chained command event = %v", second)
	}
}

func TestSchemaCall(t *testing.T) {
	schema := `{"type":"object","properties":{"title":{"type":"string"},"tasks":{"type":"array"}},"required":["title","tasks"]}`
	api := newFakeAPI(t, textMessage(`{"title": "plan", "tasks": [{"id": "a"}]}`))
	args := []string{"--output-format", "stream-json", "--disable-slash-commands", "--model", "deepseek-flash", "--effort", "LOW", "--json-schema", schema, "-p", "plan as json"}
	var stdout, stderr bytes.Buffer
	if code := Run(args, api.env(), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s %s", code, stdout.String(), stderr.String())
	}
	ev := events(t, stdout.String())
	res := ev[len(ev)-1]["result"].(map[string]any)
	structured, _ := json.Marshal(res["structured_output"])
	if string(structured) != `{"tasks":[{"id":"a"}],"title":"plan"}` {
		t.Errorf("structured_output = %s", structured)
	}
	req := api.requests[0]
	if req["model"] != "deepseek-flash" || req["reasoning_effort"] != "low" {
		t.Errorf("model %v, effort %v", req["model"], req["reasoning_effort"])
	}
	if _, has := req["tools"]; has {
		t.Error("a call with no allowed command must not offer tools")
	}
	if req["response_format"].(map[string]any)["type"] != "json_object" {
		t.Errorf("response_format = %v", req["response_format"])
	}
}

func TestTextMode(t *testing.T) {
	api := newFakeAPI(t, textMessage("plain answer\n"))
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"-p", "question"}, api.env("FAUXGY_MODEL=deepseek-flash"), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr.String())
	}
	if stdout.String() != "plain answer\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	if api.requests[0]["model"] != "deepseek-flash" {
		t.Errorf("model = %v, want FAUXGY_MODEL", api.requests[0]["model"])
	}
}

func TestErrorsBecomeResultEvents(t *testing.T) {
	api := newFakeAPI(t) // every request fails with HTTP 400
	tests := []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{"api error", []string{"--output-format", "stream-json", "-p", "x"}, api.env(), "no reply left"},
		{"no key", []string{"--output-format", "stream-json", "-p", "x"}, nil, "DEEPSEEK_API_KEY"},
		{"no prompt", []string{"--output-format", "stream-json"}, api.env(), "no prompt"},
		{"bad settings", []string{"--output-format", "stream-json", "--settings", "{", "-p", "x"}, api.env(), "--settings"},
		{"bad effort", []string{"--output-format", "stream-json", "--effort", "huge", "-p", "x"}, api.env(), "--effort"},
		{"bad turns", []string{"--output-format", "stream-json", "-p", "x"}, api.env("FAUXGY_MAX_TURNS=zero"), "FAUXGY_MAX_TURNS"},
		{"bad timeout", []string{"--output-format", "stream-json", "-p", "x"}, api.env("FAUXGY_COMMAND_TIMEOUT=soon"), "FAUXGY_COMMAND_TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run(tt.args, tt.env, &stdout, &stderr); code != 1 {
				t.Fatalf("exit code %d, want 1", code)
			}
			ev := events(t, stdout.String())
			res, ok := ev[len(ev)-1]["result"].(map[string]any)
			if !ok || res["status"] != "ERROR" || !strings.Contains(res["error"].(string), tt.want) {
				t.Errorf("last event = %v, want an ERROR result with %q", ev[len(ev)-1], tt.want)
			}
		})
	}
}

func TestUsageErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"--no-such-flag"}, nil, &stdout, &stderr); code != 2 {
		t.Errorf("unknown flag: exit code %d, want 2", code)
	}
	stderr.Reset()
	if code := Run([]string{"--output-format", "xml", "-p", "x"}, nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "xml") {
		t.Errorf("bad format: exit code %d, stderr %q", code, stderr.String())
	}
	stdout.Reset()
	if code := Run([]string{"--version"}, nil, &stdout, &stderr); code != 0 || stdout.String() != "fauxgy "+Version+"\n" {
		t.Errorf("--version: exit code %d, stdout %q", code, stdout.String())
	}
	stderr.Reset()
	if code := Run([]string{"-p", "x"}, nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "DEEPSEEK_API_KEY") {
		t.Errorf("text mode error: exit code %d, stderr %q", code, stderr.String())
	}
}

func TestSkipPermissionsAndLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "fauxgy.log")
	api := newFakeAPI(t, toolCallMessage("c1", "/bin/echo free"), textMessage("ok"))
	args := []string{"--output-format", "stream-json", "--dangerously-skip-permissions", "-p", "x"}
	var stdout, stderr bytes.Buffer
	if code := Run(args, api.env("FAUXGY_LOG="+logPath), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `Command output:\nfree\n`) {
		t.Errorf("the command did not run: %s", stdout.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		kinds = append(kinds, rec["kind"].(string))
	}
	if got := strings.Join(kinds, ","); got != "start,reply,command,reply,end" {
		t.Errorf("log kinds = %s", got)
	}
	if strings.Contains(string(data), "sk-test") {
		t.Error("the log holds the API key")
	}
}

func TestResolveModel(t *testing.T) {
	tests := []struct{ requested, fallback, want string }{
		{"", "", DefaultModel},
		{"hydrogen-l-tf-medium", "", DefaultModel},
		{"hydrogen-l-tf-medium", "deepseek-flash", "deepseek-flash"},
		{"deepseek-flash", "deepseek-v4-pro", "deepseek-flash"},
		{" deepseek-v4-pro ", "", "deepseek-v4-pro"},
	}
	for _, tt := range tests {
		if got := resolveModel(tt.requested, tt.fallback); got != tt.want {
			t.Errorf("resolveModel(%q, %q) = %q, want %q", tt.requested, tt.fallback, got, tt.want)
		}
	}
}
