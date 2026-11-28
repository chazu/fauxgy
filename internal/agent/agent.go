// Package agent runs one agy-style call: it sends a prompt to the model, runs
// the commands that the model asks for, and returns the final response.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chazu/fauxgy/internal/agyproto"
	"github.com/chazu/fauxgy/internal/deepseek"
	"github.com/chazu/fauxgy/internal/jsonschema"
	"github.com/chazu/fauxgy/internal/shellwords"
)

// Defaults for Config fields that are zero.
const (
	DefaultMaxTurns       = 80
	DefaultCommandTimeout = 10 * time.Minute
	DefaultMaxOutput      = 40_000
)

const (
	// maxEmptyReplies is how often the agent asks again after a reply with
	// no text. The API documents that JSON mode can return blank content.
	maxEmptyReplies = 2
	// maxSchemaRepairs is how often the agent asks again after a reply that
	// does not fit the JSON schema.
	maxSchemaRepairs = 3
	// extraTurns bounds the calls after the turn limit, for the final
	// response and its repairs.
	extraTurns = 8
)

// Chat sends one chat completion request. *deepseek.Client implements it.
type Chat interface {
	Complete(ctx context.Context, req deepseek.Request) (deepseek.Response, error)
}

// Events receives progress while the call runs. *agyproto.Writer implements
// it.
type Events interface {
	Text(text string)
	ToolStart(name string, params map[string]any) int
	ToolEnd(step int, name string, params map[string]any, output, errText string)
}

// Exec runs one program to its end. It returns the combined output and the
// exit code. A non-nil error means the program did not run to an exit code:
// it did not start, or the timeout stopped it.
type Exec func(ctx context.Context, argv []string, maxOutput int) (output string, exitCode int, err error)

// Config describes one call.
type Config struct {
	Model string
	// Effort is the reasoning effort. Empty uses the model's default.
	Effort string
	Prompt string
	// Schema is a JSON schema for the final response, or nil.
	Schema []byte
	// Allow lists the programs that run_command may start. The first word of
	// a command line must equal one entry exactly.
	Allow []string
	// AllowAny lets run_command start every program.
	AllowAny bool
	// MaxTurns is the number of model replies that may call tools.
	MaxTurns int
	// CommandTimeout bounds one command.
	CommandTimeout time.Duration
	// MaxOutput is the number of bytes of one command's output that the
	// model sees. The agent keeps the start and the end.
	MaxOutput int
	// Exec defaults to RunProgram.
	Exec Exec
	// Log receives debug records, or is nil.
	Log func(kind string, fields map[string]any)
}

// Outcome is the result of a call.
type Outcome struct {
	Response string
	// Structured is the JSON object that fits Config.Schema, or nil.
	Structured json.RawMessage
	Turns      int
	Usage      deepseek.Usage
}

// commandParams is the schema of the run_command tool. BypassSandbox exists
// because axo's worker prompt tells the model to set it.
const commandParams = `{"type":"object","properties":{"CommandLine":{"type":"string","description":"The command line: a program and its arguments. No shell runs it. Put an argument that has spaces or shell syntax in single quotes."},"BypassSandbox":{"type":"boolean","description":"Accepted for compatibility with agy. It has no effect."}},"required":["CommandLine"]}`

// Run does one call. It returns an error when the model or the API fails.
// A command that fails is not an error: the model sees the failure.
func Run(ctx context.Context, cfg Config, chat Chat, events Events) (Outcome, error) {
	if strings.TrimSpace(cfg.Prompt) == "" {
		return Outcome{}, errors.New("the prompt is empty")
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = DefaultMaxTurns
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = DefaultCommandTimeout
	}
	if cfg.MaxOutput <= 0 {
		cfg.MaxOutput = DefaultMaxOutput
	}
	if cfg.Exec == nil {
		cfg.Exec = RunProgram
	}
	var schema *jsonschema.Schema
	if len(cfg.Schema) > 0 {
		s, err := jsonschema.Parse(cfg.Schema)
		if err != nil {
			return Outcome{}, err
		}
		schema = s
	}
	useTools := cfg.AllowAny || len(cfg.Allow) > 0

	messages := []json.RawMessage{
		deepseek.Message{Role: deepseek.RoleSystem, Content: systemPrompt(cfg, useTools)}.Raw(),
		deepseek.Message{Role: deepseek.RoleUser, Content: cfg.Prompt}.Raw(),
	}
	user := func(text string) {
		messages = append(messages, deepseek.Message{Role: deepseek.RoleUser, Content: text}.Raw())
	}

	var out Outcome
	emptyReplies, schemaRepairs := 0, 0
	for call := 1; call <= cfg.MaxTurns+extraTurns; call++ {
		toolsOpen := useTools && call <= cfg.MaxTurns
		req := deepseek.Request{Model: cfg.Model, Messages: messages, ReasoningEffort: cfg.Effort}
		switch {
		case useTools:
			// The tools stay in every request. The API rejects a later
			// request that drops them while reasoning_content is present.
			req.Tools = []deepseek.Tool{commandTool(cfg)}
			if !toolsOpen {
				req.ToolChoice = "none"
			}
		case schema != nil:
			req.ResponseFormat = deepseek.JSONObject
		}
		resp, err := chat.Complete(ctx, req)
		if err != nil {
			return out, err
		}
		out.Turns = call
		out.Usage.PromptTokens += resp.Usage.PromptTokens
		out.Usage.CompletionTokens += resp.Usage.CompletionTokens
		out.Usage.TotalTokens += resp.Usage.TotalTokens
		out.Usage.CacheHitTokens += resp.Usage.CacheHitTokens
		cfg.log("reply", map[string]any{
			"call": call, "finish_reason": resp.FinishReason, "tool_calls": len(resp.ToolCalls),
			"content_chars": len(resp.Content), "reasoning_chars": len(resp.ReasoningContent),
			"prompt_tokens": resp.Usage.PromptTokens, "completion_tokens": resp.Usage.CompletionTokens,
			"cache_hit_tokens": resp.Usage.CacheHitTokens,
		})
		messages = append(messages, resp.Raw)

		if len(resp.ToolCalls) > 0 {
			events.Text(resp.Content)
			for _, tc := range resp.ToolCalls {
				var result string
				if toolsOpen {
					result = runTool(ctx, cfg, events, tc)
				} else {
					result = "Error: the command did not run. You have no turns left."
				}
				messages = append(messages, deepseek.Message{Role: deepseek.RoleTool, ToolCallID: tc.ID, Content: result}.Raw())
			}
			if err := ctx.Err(); err != nil {
				return out, err
			}
			if call >= cfg.MaxTurns {
				user("You reached the limit of turns. Do not run more commands. Write your final response now, in the form that the task asks for.")
			}
			continue
		}

		if strings.TrimSpace(resp.Content) == "" {
			if emptyReplies >= maxEmptyReplies {
				return out, fmt.Errorf("the model returned no text %d times (finish reason %q)", emptyReplies+1, resp.FinishReason)
			}
			emptyReplies++
			user("Your last reply had no text. Write your final response now.")
			continue
		}
		events.Text(resp.Content)

		if schema == nil {
			out.Response = resp.Content
			return out, nil
		}
		structured, err := fitSchema(schema, resp.Content)
		if err == nil {
			out.Response = resp.Content
			out.Structured = structured
			return out, nil
		}
		if schemaRepairs >= maxSchemaRepairs {
			return out, fmt.Errorf("the model did not return JSON that fits the schema: %w", err)
		}
		schemaRepairs++
		user("Your last reply is not acceptable: " + err.Error() + ". Reply again with only one JSON object that fits the schema.")
	}
	return out, fmt.Errorf("the model did not finish in %d calls", cfg.MaxTurns+extraTurns)
}

func (cfg Config) log(kind string, fields map[string]any) {
	if cfg.Log != nil {
		cfg.Log(kind, fields)
	}
}

func commandTool(cfg Config) deepseek.Tool {
	desc := "Run one program on the local host and return its exit code and its output (stdout and stderr together). No shell runs the command line, so pipes, redirects, && and variables do not work at the top level. They work inside a single-quoted argument that another shell receives."
	if cfg.AllowAny {
		desc += " Every program is allowed."
	} else {
		desc += " The first word must be one of these programs, written exactly: " + strings.Join(cfg.Allow, ", ") + "."
	}
	return deepseek.Tool{Type: "function", Function: deepseek.Function{
		Name:        agyproto.RunCommand,
		Description: desc,
		Parameters:  json.RawMessage(commandParams),
	}}
}

func systemPrompt(cfg Config, useTools bool) string {
	var b strings.Builder
	b.WriteString("You are a non-interactive agent. No person reads your messages while you work, so do not ask questions and do not wait for an answer. Do the task in the user message, then write your final response.\n")
	if useTools {
		b.WriteString("\nYou have one tool, `" + agyproto.RunCommand + "`. It starts one program directly, without a shell. Each call costs one turn, and you have at most ")
		fmt.Fprintf(&b, "%d turns, so put related work in one call. ", cfg.MaxTurns)
		fmt.Fprintf(&b, "A command that runs longer than %s is stopped. Long output is cut in the middle.\n", cfg.CommandTimeout)
	} else {
		b.WriteString("\nYou have no tools. Answer from the user message alone.\n")
	}
	if len(cfg.Schema) > 0 {
		b.WriteString("\nYour final response must be only one JSON object, with no text around it, that fits this JSON schema:\n")
		b.Write(cfg.Schema)
		b.WriteString("\n")
	}
	return b.String()
}

// runTool runs one tool call and returns the text that the model sees.
func runTool(ctx context.Context, cfg Config, events Events, tc deepseek.ToolCall) string {
	name := tc.Function.Name
	params := map[string]any{}
	fail := func(msg string) string {
		step := events.ToolStart(name, params)
		events.ToolEnd(step, name, params, "", msg)
		cfg.log("tool_refused", map[string]any{"tool": name, "reason": msg})
		return "Error: " + msg
	}
	if name != agyproto.RunCommand {
		return fail(fmt.Sprintf("the tool %q does not exist. The only tool is %s", name, agyproto.RunCommand))
	}
	var args struct {
		CommandLine string `json:"CommandLine"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fail("the tool arguments are not valid JSON: " + err.Error())
	}
	params["CommandLine"] = args.CommandLine
	argv, err := shellwords.Split(args.CommandLine)
	if err != nil {
		return fail(err.Error())
	}
	if !cfg.AllowAny && !slices.Contains(cfg.Allow, argv[0]) {
		return fail(fmt.Sprintf("the program %q is not allowed. Allowed programs: %s", argv[0], strings.Join(cfg.Allow, ", ")))
	}

	step := events.ToolStart(name, params)
	start := time.Now()
	cmdCtx, cancel := context.WithTimeout(ctx, cfg.CommandTimeout)
	output, code, err := cfg.Exec(cmdCtx, argv, cfg.MaxOutput)
	timedOut := cmdCtx.Err() == context.DeadlineExceeded
	cancel()
	cfg.log("command", map[string]any{
		"argv": argv, "exit_code": code, "seconds": time.Since(start).Seconds(),
		"output_bytes": len(output), "error": errString(err),
	})
	switch {
	case timedOut:
		msg := fmt.Sprintf("the command ran longer than %s and was stopped", cfg.CommandTimeout)
		events.ToolEnd(step, name, params, output, msg)
		return "Error: " + msg + ".\nCommand output:\n" + output
	case err != nil:
		events.ToolEnd(step, name, params, output, err.Error())
		return "Error: " + err.Error()
	}
	result := agyproto.CommandOutput(code, output)
	events.ToolEnd(step, name, params, result, "")
	return result
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// fitSchema finds a JSON value in text and checks it against the schema. It
// returns the value in compact form.
func fitSchema(schema *jsonschema.Schema, text string) (json.RawMessage, error) {
	var firstErr error
	for _, candidate := range jsonCandidates(text) {
		var value any
		if err := json.Unmarshal([]byte(candidate), &value); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("it is not valid JSON (%v)", err)
			}
			continue
		}
		if err := schema.Validate(value); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		compact, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		return compact, nil
	}
	if firstErr == nil {
		firstErr = errors.New("it has no JSON object")
	}
	return nil, firstErr
}

// jsonCandidates returns the parts of text that can be the JSON reply: the
// whole text, the content of the last code fence, and the span from the
// first brace to the last brace.
func jsonCandidates(text string) []string {
	text = strings.TrimSpace(text)
	out := []string{text}
	if end := strings.LastIndex(text, "```"); end > 0 {
		if start := strings.LastIndex(text[:end], "```"); start >= 0 {
			body := text[start+3 : end]
			if nl := strings.IndexByte(body, '\n'); nl >= 0 {
				out = append(out, strings.TrimSpace(body[nl+1:]))
			}
		}
	}
	if first, last := strings.IndexByte(text, '{'), strings.LastIndexByte(text, '}'); first >= 0 && last > first {
		out = append(out, text[first:last+1])
	}
	return out
}
