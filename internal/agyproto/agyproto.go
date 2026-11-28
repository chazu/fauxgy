// Package agyproto writes the events of `agy --output-format stream-json` and
// reads the permission rules of `agy --settings`.
//
// The shapes follow the parser in github.com/rakyll/axo (agy.go). axo needs
// only the result event. It shows the others in its live view.
package agyproto

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Result statuses. axo treats "ERROR" as a failed call.
const (
	StatusSuccess = "SUCCESS"
	StatusError   = "ERROR"
)

// Tool step states.
const (
	StateActive = "ACTIVE"
	StateDone   = "DONE"
	StateError  = "ERROR"
)

// RunCommand is the name of agy's shell tool. Its command line is in the
// parameter CommandLine.
const RunCommand = "run_command"

type envelope struct {
	Event      string      `json:"event"`
	Init       *initEvent  `json:"init,omitempty"`
	StepUpdate *stepUpdate `json:"step_update,omitempty"`
	Result     *result     `json:"result,omitempty"`
}

type initEvent struct {
	Model string `json:"model"`
}

type stepUpdate struct {
	StepIndex int       `json:"step_index"`
	State     string    `json:"state"`
	StepType  string    `json:"step_type"`
	TextDelta string    `json:"text_delta,omitempty"`
	ToolName  string    `json:"tool_name,omitempty"`
	ToolInfo  *toolInfo `json:"tool_info,omitempty"`
}

type toolInfo struct {
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters"`
	Output     string         `json:"output,omitempty"`
	Error      string         `json:"error,omitempty"`
}

type result struct {
	Status     string          `json:"status"`
	Response   string          `json:"response"`
	Structured json.RawMessage `json:"structured_output,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// Writer writes one JSON object per line. It is safe for concurrent use.
type Writer struct {
	mu   sync.Mutex
	enc  *json.Encoder
	step int
	err  error
}

// NewWriter returns a Writer that writes to w.
func NewWriter(w io.Writer) *Writer {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &Writer{enc: enc}
}

// Err returns the first write error.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

func (w *Writer) write(e envelope) {
	if err := w.enc.Encode(e); err != nil && w.err == nil {
		w.err = err
	}
}

// Init reports the model that serves this call.
func (w *Writer) Init(model string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write(envelope{Event: "init", Init: &initEvent{Model: model}})
}

// Text reports text that the model wrote. Empty text writes nothing.
func (w *Writer) Text(text string) {
	if text == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.step++
	w.write(envelope{Event: "step_update", StepUpdate: &stepUpdate{
		StepIndex: w.step, State: StateDone, StepType: "agent_response", TextDelta: text,
	}})
}

// ToolStart reports that a tool call started. It returns the step index to
// pass to ToolEnd.
func (w *Writer) ToolStart(name string, params map[string]any) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.step++
	w.write(envelope{Event: "step_update", StepUpdate: &stepUpdate{
		StepIndex: w.step, State: StateActive, StepType: "tool", ToolName: name,
		ToolInfo: &toolInfo{Name: name, Parameters: params},
	}})
	return w.step
}

// ToolEnd reports the end of the tool call that ToolStart announced. A
// non-empty errText marks the call as failed.
func (w *Writer) ToolEnd(step int, name string, params map[string]any, output, errText string) {
	state := StateDone
	if errText != "" {
		state = StateError
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write(envelope{Event: "step_update", StepUpdate: &stepUpdate{
		StepIndex: step, State: state, StepType: "tool", ToolName: name,
		ToolInfo: &toolInfo{Name: name, Parameters: params, Output: output, Error: errText},
	}})
}

// Result writes the final event of a successful call. structured is the JSON
// object that fits --json-schema, or nil.
func (w *Writer) Result(response string, structured json.RawMessage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write(envelope{Event: "result", Result: &result{Status: StatusSuccess, Response: response, Structured: structured}})
}

// Failure writes the final event of a failed call.
func (w *Writer) Failure(response, errText string) {
	if errText == "" {
		errText = "the call failed"
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write(envelope{Event: "result", Result: &result{Status: StatusError, Response: response, Error: errText}})
}

// CommandOutput formats the result of a command the way agy does. axo reads
// the exit code and the first output line from this text.
func CommandOutput(exitCode int, output string) string {
	return fmt.Sprintf("Command exited with code %d.\nCommand output:\n%s", exitCode, output)
}

// AllowedCommands returns the programs that the `agy --settings` JSON allows
// with rules of the form command(<program>). It ignores other rules, such as
// mcp(...). Empty settings allow nothing.
func AllowedCommands(settings string) ([]string, error) {
	if strings.TrimSpace(settings) == "" {
		return nil, nil
	}
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(settings), &doc); err != nil {
		return nil, fmt.Errorf("parsing --settings: %w", err)
	}
	var out []string
	for _, rule := range doc.Permissions.Allow {
		rule = strings.TrimSpace(rule)
		if body, ok := strings.CutPrefix(rule, "command("); ok && strings.HasSuffix(body, ")") {
			if prog := strings.TrimSpace(strings.TrimSuffix(body, ")")); prog != "" {
				out = append(out, prog)
			}
		}
	}
	return out, nil
}
