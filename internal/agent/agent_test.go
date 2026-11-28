package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chazu/fauxgy/internal/deepseek"
)

// fakeChat returns scripted replies and records the requests.
type fakeChat struct {
	replies  []deepseek.Response
	requests []deepseek.Request
}

func (f *fakeChat) Complete(_ context.Context, req deepseek.Request) (deepseek.Response, error) {
	// Copy the messages: the agent appends to its slice after the call.
	req.Messages = append([]json.RawMessage(nil), req.Messages...)
	f.requests = append(f.requests, req)
	if len(f.replies) == 0 {
		return deepseek.Response{}, errors.New("fakeChat: no reply left")
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return r, nil
}

// messages decodes the messages of request i.
func (f *fakeChat) messages(t *testing.T, i int) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range f.requests[i].Messages {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("message %s: %v", raw, err)
		}
		out = append(out, m)
	}
	return out
}

func text(content string) deepseek.Response {
	raw, _ := json.Marshal(map[string]any{"role": "assistant", "content": content, "reasoning_content": "because"})
	return deepseek.Response{Raw: raw, Content: content, FinishReason: "stop", Usage: deepseek.Usage{TotalTokens: 10}}
}

func call(id, commandLine string) deepseek.Response {
	args, _ := json.Marshal(map[string]any{"CommandLine": commandLine, "BypassSandbox": true})
	tc := deepseek.ToolCall{ID: id, Type: "function"}
	tc.Function.Name = "run_command"
	tc.Function.Arguments = string(args)
	raw, _ := json.Marshal(map[string]any{
		"role": "assistant", "content": "", "reasoning_content": "think " + id,
		"tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "run_command", "arguments": string(args)}}},
	})
	return deepseek.Response{Raw: raw, ToolCalls: []deepseek.ToolCall{tc}, FinishReason: "tool_calls", Usage: deepseek.Usage{TotalTokens: 10}}
}

// fakeEvents records events as short strings.
type fakeEvents struct{ log []string }

func (e *fakeEvents) Text(s string) {
	if s != "" {
		e.log = append(e.log, "text:"+s)
	}
}
func (e *fakeEvents) ToolStart(name string, params map[string]any) int {
	e.log = append(e.log, fmt.Sprintf("start:%s:%v", name, params["CommandLine"]))
	return len(e.log)
}
func (e *fakeEvents) ToolEnd(_ int, name string, _ map[string]any, output, errText string) {
	e.log = append(e.log, fmt.Sprintf("end:%s:%s:%s", name, output, errText))
}

// fakeExec records each argv and returns a fixed result.
type fakeExec struct {
	calls  [][]string
	output string
	code   int
	err    error
}

func (f *fakeExec) run(_ context.Context, argv []string, _ int) (string, int, error) {
	f.calls = append(f.calls, argv)
	return f.output, f.code, f.err
}

func TestRunWithoutToolsReturnsText(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{text("the answer")}}
	ev := &fakeEvents{}
	out, err := Run(context.Background(), Config{Model: "m", Effort: "low", Prompt: "question"}, chat, ev)
	if err != nil {
		t.Fatal(err)
	}
	if out.Response != "the answer" || out.Structured != nil || out.Turns != 1 || out.Usage.TotalTokens != 10 {
		t.Errorf("outcome = %+v", out)
	}
	req := chat.requests[0]
	if req.Model != "m" || req.ReasoningEffort != "low" || len(req.Tools) != 0 || req.ResponseFormat != nil {
		t.Errorf("request = %+v", req)
	}
	msgs := chat.messages(t, 0)
	if msgs[0]["role"] != "system" || !strings.Contains(msgs[0]["content"].(string), "You have no tools") {
		t.Errorf("system message = %v", msgs[0])
	}
	if msgs[1]["role"] != "user" || msgs[1]["content"] != "question" {
		t.Errorf("user message = %v", msgs[1])
	}
	if len(ev.log) != 1 || ev.log[0] != "text:the answer" {
		t.Errorf("events = %q", ev.log)
	}
}

func TestRunToolLoop(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{
		call("c1", `/bin/ax -a default ssh t1 -- sh -lc 'cd /workspace && ls | wc -l'`),
		text("done: 3 files"),
	}}
	ev := &fakeEvents{}
	ex := &fakeExec{output: "3\n"}
	out, err := Run(context.Background(), Config{Model: "m", Prompt: "count files", Allow: []string{"/bin/ax"}, Exec: ex.run}, chat, ev)
	if err != nil {
		t.Fatal(err)
	}
	if out.Response != "done: 3 files" || out.Turns != 2 {
		t.Errorf("outcome = %+v", out)
	}
	want := []string{"/bin/ax", "-a", "default", "ssh", "t1", "--", "sh", "-lc", "cd /workspace && ls | wc -l"}
	if len(ex.calls) != 1 || strings.Join(ex.calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Errorf("exec argv = %q, want %q", ex.calls, want)
	}
	if len(chat.requests[0].Tools) != 1 || chat.requests[0].Tools[0].Function.Name != "run_command" {
		t.Errorf("tools = %+v", chat.requests[0].Tools)
	}
	if !strings.Contains(chat.requests[0].Tools[0].Function.Description, "/bin/ax") {
		t.Error("the tool description must name the allowed program")
	}
	// The second request must hold the unchanged assistant message, with its
	// reasoning_content, and then the tool result.
	msgs := chat.messages(t, 1)
	if len(msgs) != 4 {
		t.Fatalf("second request has %d messages, want 4", len(msgs))
	}
	if msgs[2]["role"] != "assistant" || msgs[2]["reasoning_content"] != "think c1" {
		t.Errorf("assistant message = %v", msgs[2])
	}
	if msgs[3]["role"] != "tool" || msgs[3]["tool_call_id"] != "c1" || msgs[3]["content"] != "Command exited with code 0.\nCommand output:\n3\n" {
		t.Errorf("tool message = %v", msgs[3])
	}
	wantEvents := []string{
		"start:run_command:/bin/ax -a default ssh t1 -- sh -lc 'cd /workspace && ls | wc -l'",
		"end:run_command:Command exited with code 0.\nCommand output:\n3\n:",
		"text:done: 3 files",
	}
	if strings.Join(ev.log, "|") != strings.Join(wantEvents, "|") {
		t.Errorf("events = %q\nwant     %q", ev.log, wantEvents)
	}
}

func TestRunReportsFailedCommandToModel(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{call("c1", "ax ssh t -- false"), text("it failed")}}
	ex := &fakeExec{output: "boom\n", code: 2}
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, Exec: ex.run}, chat, &fakeEvents{}); err != nil {
		t.Fatal(err)
	}
	if got := chat.messages(t, 1)[3]["content"]; got != "Command exited with code 2.\nCommand output:\nboom\n" {
		t.Errorf("tool message = %q", got)
	}
}

func TestRunRefusesCommands(t *testing.T) {
	tests := []struct {
		name, commandLine, want string
	}{
		{"other program", "rm -rf /", `the program "rm" is not allowed`},
		{"path that only looks like ax", "/tmp/ax ssh t", `the program "/tmp/ax" is not allowed`},
		{"chained command", "ax ssh t -- ls; rm -rf /", "shell operator"},
		{"substitution", "ax $(cat /etc/passwd)", "shell operator"},
		{"empty", "  ", "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chat := &fakeChat{replies: []deepseek.Response{call("c1", tt.commandLine), text("ok")}}
			ev := &fakeEvents{}
			ex := &fakeExec{}
			if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, Exec: ex.run}, chat, ev); err != nil {
				t.Fatal(err)
			}
			if len(ex.calls) != 0 {
				t.Fatalf("the command ran: %q", ex.calls)
			}
			got := chat.messages(t, 1)[3]["content"].(string)
			if !strings.HasPrefix(got, "Error: ") || !strings.Contains(got, tt.want) {
				t.Errorf("tool message = %q, want an error with %q", got, tt.want)
			}
			if len(ev.log) < 2 || !strings.Contains(ev.log[1], tt.want) {
				t.Errorf("events = %q, want a failed tool end", ev.log)
			}
		})
	}
}

func TestRunRefusesUnknownToolAndBadArguments(t *testing.T) {
	bad := call("c1", "ax ssh t")
	bad.ToolCalls[0].Function.Name = "write_file"
	broken := call("c2", "ax ssh t")
	broken.ToolCalls[0].Function.Arguments = "{not json"
	chat := &fakeChat{replies: []deepseek.Response{bad, broken, text("ok")}}
	ex := &fakeExec{}
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, Exec: ex.run}, chat, &fakeEvents{}); err != nil {
		t.Fatal(err)
	}
	if len(ex.calls) != 0 {
		t.Fatalf("a command ran: %q", ex.calls)
	}
	if got := chat.messages(t, 1)[3]["content"].(string); !strings.Contains(got, `"write_file" does not exist`) {
		t.Errorf("unknown tool message = %q", got)
	}
	if got := chat.messages(t, 2)[5]["content"].(string); !strings.Contains(got, "not valid JSON") {
		t.Errorf("bad arguments message = %q", got)
	}
}

func TestRunAllowAny(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{call("c1", "uname -a"), text("ok")}}
	ex := &fakeExec{}
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p", AllowAny: true, Exec: ex.run}, chat, &fakeEvents{}); err != nil {
		t.Fatal(err)
	}
	if len(ex.calls) != 1 || ex.calls[0][0] != "uname" {
		t.Errorf("exec calls = %q", ex.calls)
	}
}

const verdictSchema = `{"type":"object","properties":{"complete":{"type":"boolean"},"reason":{"type":"string"}},"required":["complete","reason"]}`

func TestRunSchema(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{text("```json\n{\"complete\": true, \"reason\": \"all done\"}\n```")}}
	out, err := Run(context.Background(), Config{Model: "m", Prompt: "review as json", Schema: []byte(verdictSchema)}, chat, &fakeEvents{})
	if err != nil {
		t.Fatal(err)
	}
	if string(out.Structured) != `{"complete":true,"reason":"all done"}` {
		t.Errorf("structured = %s", out.Structured)
	}
	if chat.requests[0].ResponseFormat == nil || chat.requests[0].ResponseFormat.Type != "json_object" {
		t.Errorf("a schema call without tools must use JSON mode: %+v", chat.requests[0].ResponseFormat)
	}
	if sys := chat.messages(t, 0)[0]["content"].(string); !strings.Contains(sys, verdictSchema) {
		t.Error("the system message must hold the schema")
	}
}

func TestRunSchemaRepair(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{
		text(`{"complete": "yes", "reason": "x"}`),
		text(`Here it is: {"complete": false, "reason": "tests are missing"} as asked.`),
	}}
	out, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Schema: []byte(verdictSchema)}, chat, &fakeEvents{})
	if err != nil {
		t.Fatal(err)
	}
	if string(out.Structured) != `{"complete":false,"reason":"tests are missing"}` {
		t.Errorf("structured = %s", out.Structured)
	}
	repair := chat.messages(t, 1)[3]["content"].(string)
	if !strings.Contains(repair, "$.complete must be of type boolean") {
		t.Errorf("repair message = %q", repair)
	}
}

func TestRunSchemaGivesUp(t *testing.T) {
	var replies []deepseek.Response
	for range maxSchemaRepairs + 1 {
		replies = append(replies, text("not json at all"))
	}
	chat := &fakeChat{replies: replies}
	_, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Schema: []byte(verdictSchema)}, chat, &fakeEvents{})
	if err == nil || !strings.Contains(err.Error(), "fits the schema") {
		t.Fatalf("err = %v", err)
	}
	if len(chat.requests) != maxSchemaRepairs+1 {
		t.Errorf("requests = %d, want %d", len(chat.requests), maxSchemaRepairs+1)
	}
}

func TestRunEmptyReply(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{text("  \n"), text("now with text")}}
	out, err := Run(context.Background(), Config{Model: "m", Prompt: "p"}, chat, &fakeEvents{})
	if err != nil || out.Response != "now with text" {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	chat = &fakeChat{replies: []deepseek.Response{text(""), text(""), text("")}}
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p"}, chat, &fakeEvents{}); err == nil || !strings.Contains(err.Error(), "no text") {
		t.Fatalf("err = %v, want an error about no text", err)
	}
}

func TestRunTurnLimit(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{
		call("c1", "ax ssh t -- one"),
		call("c2", "ax ssh t -- two"),
		call("c3", "ax ssh t -- three"),
		text("final report"),
	}}
	ex := &fakeExec{}
	out, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, MaxTurns: 2, Exec: ex.run}, chat, &fakeEvents{})
	if err != nil || out.Response != "final report" {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	if len(ex.calls) != 2 {
		t.Errorf("commands run = %d, want 2", len(ex.calls))
	}
	if chat.requests[1].ToolChoice != "" || chat.requests[2].ToolChoice != "none" {
		t.Errorf("tool_choice = %q then %q, want empty then none", chat.requests[1].ToolChoice, chat.requests[2].ToolChoice)
	}
	if len(chat.requests[2].Tools) != 1 {
		t.Error("the tools must stay in the request after the turn limit")
	}
	third := chat.messages(t, 2)
	if last := third[len(third)-1]; last["role"] != "user" || !strings.Contains(last["content"].(string), "limit of turns") {
		t.Errorf("last message of the third request = %v", last)
	}
	// A tool call after the limit gets a refusal, then the reminder again.
	fourth := chat.messages(t, 3)
	if got := fourth[len(fourth)-2]; got["role"] != "tool" || !strings.Contains(got["content"].(string), "did not run") {
		t.Errorf("a tool call after the limit must get a refusal, got %v", got)
	}
}

func TestRunNeverEnds(t *testing.T) {
	var replies []deepseek.Response
	for i := range 1 + extraTurns {
		replies = append(replies, call(fmt.Sprintf("c%d", i), "ax ssh t"))
	}
	chat := &fakeChat{replies: replies}
	_, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, MaxTurns: 1, Exec: (&fakeExec{}).run}, chat, &fakeEvents{})
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunErrors(t *testing.T) {
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: " "}, &fakeChat{}, &fakeEvents{}); err == nil {
		t.Error("an empty prompt must be an error")
	}
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p", Schema: []byte("{bad")}, &fakeChat{}, &fakeEvents{}); err == nil {
		t.Error("a bad schema must be an error")
	}
	if _, err := Run(context.Background(), Config{Model: "m", Prompt: "p"}, &fakeChat{}, &fakeEvents{}); err == nil {
		t.Error("an API error must be returned")
	}
}

func TestRunStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	chat := &fakeChat{replies: []deepseek.Response{call("c1", "ax ssh t"), text("never")}}
	ex := func(context.Context, []string, int) (string, int, error) {
		cancel()
		return "", -1, context.Canceled
	}
	if _, err := Run(ctx, Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, Exec: ex}, chat, &fakeEvents{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(chat.requests) != 1 {
		t.Errorf("requests = %d, want 1", len(chat.requests))
	}
}

func TestRunCommandTimeout(t *testing.T) {
	chat := &fakeChat{replies: []deepseek.Response{call("c1", "ax ssh t -- sleep"), text("ok")}}
	ex := func(ctx context.Context, _ []string, _ int) (string, int, error) {
		<-ctx.Done()
		return "partial", -1, ctx.Err()
	}
	cfg := Config{Model: "m", Prompt: "p", Allow: []string{"ax"}, CommandTimeout: 20 * time.Millisecond, Exec: ex}
	if _, err := Run(context.Background(), cfg, chat, &fakeEvents{}); err != nil {
		t.Fatal(err)
	}
	got := chat.messages(t, 1)[3]["content"].(string)
	if !strings.Contains(got, "was stopped") || !strings.Contains(got, "partial") {
		t.Errorf("tool message = %q", got)
	}
}

func TestRunProgram(t *testing.T) {
	out, code, err := RunProgram(context.Background(), []string{"/bin/sh", "-c", "echo out; echo err >&2; exit 3"}, 1000)
	if err != nil || code != 3 || !strings.Contains(out, "out\n") || !strings.Contains(out, "err\n") {
		t.Errorf("out = %q, code = %d, err = %v", out, code, err)
	}
	if _, _, err := RunProgram(context.Background(), []string{filepath.Join(t.TempDir(), "missing")}, 1000); err == nil {
		t.Error("a missing program must be an error")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := RunProgram(ctx, []string{"/bin/sleep", "30"}, 1000); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("a timeout must stop the program: err = %v after %s", err, time.Since(start))
	}
}

func TestRunProgramCutsLongOutput(t *testing.T) {
	script := filepath.Join(t.TempDir(), "many.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ni=0\nwhile [ $i -lt 2000 ]; do echo line-$i; i=$((i+1)); done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code, err := RunProgram(context.Background(), []string{script}, 400)
	if err != nil || code != 0 {
		t.Fatalf("code = %d, err = %v", code, err)
	}
	if !strings.HasPrefix(out, "line-0\n") || !strings.HasSuffix(out, "line-1999\n") || !strings.Contains(out, "bytes of output left out") {
		t.Errorf("out = %q", out)
	}
	if len(out) > 400+60 {
		t.Errorf("len(out) = %d, want about 400", len(out))
	}
}
