// Package cli is the command line of fauxgy. It accepts the flags that axo
// passes to `agy -p`.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chazu/fauxgy/internal/agent"
	"github.com/chazu/fauxgy/internal/agyproto"
	"github.com/chazu/fauxgy/internal/deepseek"
)

// Version is the fauxgy version.
const Version = "0.1.0"

// DefaultModel serves a call whose --model is not a DeepSeek model. axo
// passes a Gemini model name unless the user sets one.
const DefaultModel = deepseek.ModelPro

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

const usageText = `Usage: fauxgy [flags] -p PROMPT

fauxgy is a stand-in for the Antigravity CLI (agy) that sends the work to the
DeepSeek API. It accepts the flags that axo passes to agy.

Flags:
`

const envText = `
Environment:
  DEEPSEEK_API_KEY        DeepSeek API key (required)
  DEEPSEEK_BASE_URL       API base URL (default: https://api.deepseek.com)
  FAUXGY_MODEL            model for a --model that is not a DeepSeek model (default: deepseek-v4-pro)
  FAUXGY_MAX_TURNS        model replies that may run commands (default: 80)
  FAUXGY_COMMAND_TIMEOUT  time limit for one command, as a duration (default: 10m)
  FAUXGY_LOG              append debug records to this file, one JSON object for each line
`

// efforts are the values that DeepSeek accepts for reasoning_effort. It maps
// minimal to low, and medium and xhigh to high.
var efforts = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// Run runs fauxgy with the arguments after the program name. environ has the
// form of os.Environ. Run returns the exit code.
func Run(args, environ []string, stdout, stderr io.Writer) int {
	env := parseEnv(environ)

	var (
		prompt, format, settings, model, effort, mode, project, schema string
		noSlash, skipPermissions, showVersion                          bool
	)
	fs := flag.NewFlagSet("fauxgy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
		fmt.Fprint(stderr, envText)
	}
	fs.StringVar(&prompt, "p", "", "the prompt; fauxgy runs it and exits")
	fs.StringVar(&format, "output-format", "text", "text or stream-json")
	fs.StringVar(&settings, "settings", "", `session settings as JSON; rules of the form command(<program>) in permissions.allow let run_command start that program`)
	fs.StringVar(&model, "model", "", "DeepSeek model: deepseek-v4-pro or deepseek-flash; another name selects $FAUXGY_MODEL")
	fs.StringVar(&effort, "effort", "", "reasoning effort: none, low, medium, high, xhigh or max")
	fs.StringVar(&schema, "json-schema", "", "JSON schema for the final response")
	fs.BoolVar(&skipPermissions, "dangerously-skip-permissions", false, "let run_command start every program")
	fs.BoolVar(&noSlash, "disable-slash-commands", false, "accepted for agy; fauxgy has no slash commands")
	fs.StringVar(&mode, "mode", "", "accepted for agy; no effect")
	fs.StringVar(&project, "project", "", "accepted for agy; no effect")
	fs.BoolVar(&showVersion, "version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if showVersion {
		fmt.Fprintln(stdout, "fauxgy", Version)
		return exitOK
	}
	if format != "text" && format != "stream-json" {
		fmt.Fprintf(stderr, "error: --output-format %q is not supported: use text or stream-json\n", format)
		return exitUsage
	}
	if prompt == "" && fs.NArg() > 0 {
		prompt = strings.Join(fs.Args(), " ")
	}

	var writer *agyproto.Writer
	var events agent.Events = noEvents{}
	if format == "stream-json" {
		writer = agyproto.NewWriter(stdout)
		events = writer
	}
	// fail reports an error in the form that the caller reads. In
	// stream-json mode axo needs a result event, or it reports only that agy
	// left without a result.
	fail := func(err error) int {
		if writer != nil {
			writer.Failure("", err.Error())
		} else {
			fmt.Fprintln(stderr, "error:", err)
		}
		return exitError
	}

	logger, closeLog, err := openLog(env["FAUXGY_LOG"])
	if err != nil {
		return fail(err)
	}
	defer closeLog()

	cfg := agent.Config{
		Model:    resolveModel(model, env["FAUXGY_MODEL"]),
		Effort:   strings.ToLower(strings.TrimSpace(effort)),
		Prompt:   prompt,
		AllowAny: skipPermissions,
		Log:      logger,
	}
	if cfg.Effort != "" && !efforts[cfg.Effort] {
		return fail(fmt.Errorf("--effort %q is not supported: use none, low, medium, high, xhigh or max", effort))
	}
	if strings.TrimSpace(schema) != "" {
		cfg.Schema = []byte(schema)
	}
	if cfg.Allow, err = agyproto.AllowedCommands(settings); err != nil {
		return fail(err)
	}
	if v := env["FAUXGY_MAX_TURNS"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fail(fmt.Errorf("FAUXGY_MAX_TURNS %q is not a positive number", v))
		}
		cfg.MaxTurns = n
	}
	if v := env["FAUXGY_COMMAND_TIMEOUT"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fail(fmt.Errorf("FAUXGY_COMMAND_TIMEOUT %q is not a positive duration such as 10m", v))
		}
		cfg.CommandTimeout = d
	}
	if strings.TrimSpace(prompt) == "" {
		return fail(errors.New("no prompt: pass -p PROMPT"))
	}
	client := &deepseek.Client{BaseURL: env["DEEPSEEK_BASE_URL"], APIKey: env["DEEPSEEK_API_KEY"]}
	if client.APIKey == "" {
		return fail(errors.New("no DeepSeek API key: set DEEPSEEK_API_KEY"))
	}

	// axo stops a call with SIGTERM to the process group.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if writer != nil {
		writer.Init(cfg.Model)
	}
	logger("start", map[string]any{
		"model": cfg.Model, "requested_model": model, "effort": cfg.Effort, "allow": cfg.Allow,
		"allow_any": cfg.AllowAny, "schema": cfg.Schema != nil, "prompt_chars": len(prompt),
	})
	started := time.Now()
	out, err := agent.Run(ctx, cfg, client, events)
	logger("end", map[string]any{
		"seconds": time.Since(started).Seconds(), "calls": out.Turns, "error": errText(err),
		"prompt_tokens": out.Usage.PromptTokens, "completion_tokens": out.Usage.CompletionTokens,
		"cache_hit_tokens": out.Usage.CacheHitTokens,
	})
	if err != nil {
		if ctx.Err() != nil {
			// The caller stopped the call and reads no more output.
			return exitError
		}
		return fail(err)
	}
	if writer != nil {
		writer.Result(out.Response, out.Structured)
		if err := writer.Err(); err != nil {
			fmt.Fprintln(stderr, "error: writing the result:", err)
			return exitError
		}
		return exitOK
	}
	fmt.Fprintln(stdout, strings.TrimRight(out.Response, "\n"))
	return exitOK
}

// resolveModel returns the DeepSeek model for a call. axo passes agy model
// names, which DeepSeek does not know.
func resolveModel(requested, fallback string) string {
	requested = strings.TrimSpace(requested)
	if strings.HasPrefix(requested, "deepseek-") {
		return requested
	}
	if fallback = strings.TrimSpace(fallback); fallback != "" {
		return fallback
	}
	return DefaultModel
}

func parseEnv(environ []string) map[string]string {
	env := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// openLog returns a function that appends records to the file at path. With
// an empty path the function does nothing. Several fauxgy processes can
// share one file: each record is one write.
func openLog(path string) (func(kind string, fields map[string]any), func(), error) {
	if path == "" {
		return func(string, map[string]any) {}, func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("opening FAUXGY_LOG: %w", err)
	}
	var mu sync.Mutex
	pid := os.Getpid()
	logf := func(kind string, fields map[string]any) {
		rec := map[string]any{"time": time.Now().UTC().Format(time.RFC3339Nano), "pid": pid, "kind": kind}
		for k, v := range fields {
			rec[k] = v
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_, _ = f.Write(append(line, '\n'))
	}
	return logf, func() { _ = f.Close() }, nil
}

// noEvents drops progress events. Text mode prints only the final response.
type noEvents struct{}

func (noEvents) Text(string)                                         {}
func (noEvents) ToolStart(string, map[string]any) int                { return 0 }
func (noEvents) ToolEnd(int, string, map[string]any, string, string) {}
