// Package deepseek is a small client for the DeepSeek chat completions API,
// which follows the OpenAI format.
package deepseek

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is DeepSeek's API endpoint.
const DefaultBaseURL = "https://api.deepseek.com"

// Model IDs that the API accepts.
const (
	ModelPro   = "deepseek-v4-pro"
	ModelFlash = "deepseek-flash"
)

// Message roles.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// Message is one chat message that the client writes. Assistant messages
// that come from the API are kept as raw JSON instead (see Response.Raw).
type Message struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// Raw returns the message as JSON for Request.Messages.
func (m Message) Raw() json.RawMessage {
	data, err := json.Marshal(m)
	if err != nil {
		panic("deepseek: marshal message: " + err.Error())
	}
	return data
}

// Tool describes one function that the model may call.
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Function is the definition of a tool function.
type Function struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall is a function call that the model asks for.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ResponseFormat selects JSON output.
type ResponseFormat struct {
	Type string `json:"type"`
}

// JSONObject makes the model reply with one JSON object. The prompt must
// contain the word "json".
var JSONObject = &ResponseFormat{Type: "json_object"}

// Request is a chat completion request.
type Request struct {
	Model string `json:"model"`
	// Messages holds each message as JSON. An assistant message must be the
	// unchanged Response.Raw: with tools, the API returns HTTP 400 when a
	// later request leaves out a message's reasoning_content.
	Messages        []json.RawMessage `json:"messages"`
	Tools           []Tool            `json:"tools,omitempty"`
	ToolChoice      string            `json:"tool_choice,omitempty"`
	ResponseFormat  *ResponseFormat   `json:"response_format,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	MaxTokens       int               `json:"max_tokens,omitempty"`
}

// Usage counts the tokens of one request.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CacheHitTokens   int `json:"prompt_cache_hit_tokens"`
}

// Response is the first choice of a chat completion.
type Response struct {
	// Raw is the assistant message exactly as the API sent it.
	Raw              json.RawMessage
	Content          string
	ReasoningContent string
	ToolCalls        []ToolCall
	// FinishReason is stop, length, tool_calls, content_filter,
	// insufficient_system_resource or aborted.
	FinishReason string
	Model        string
	Usage        Usage
}

// APIError is an HTTP error from the API.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("DeepSeek API: HTTP %d: %s", e.Status, e.Message)
}

// Client calls the API. The zero value is not usable: set APIKey.
type Client struct {
	// BaseURL defaults to DefaultBaseURL.
	BaseURL string
	APIKey  string
	// HTTP defaults to a client with no overall timeout. Use the context to
	// bound a call: a reply with long reasoning can take minutes.
	HTTP *http.Client
	// MaxRetries is the number of retries after a failure that may be
	// temporary. Zero means 5. A negative value turns retries off.
	MaxRetries int
	// Wait pauses between retries. It defaults to a wait that the context
	// can interrupt. Tests replace it.
	Wait func(ctx context.Context, d time.Duration) error
}

// Complete sends one request and returns the first choice. It retries a
// network error and HTTP 408, 429, 500, 502, 503 and 504.
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	if c.APIKey == "" {
		return Response{}, errors.New("no DeepSeek API key: set DEEPSEEK_API_KEY")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Response{}, fmt.Errorf("encoding the request: %w", err)
	}
	retries := c.MaxRetries
	if retries == 0 {
		retries = 5
	}
	wait := c.Wait
	if wait == nil {
		wait = sleep
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		resp, retryAfter, err := c.do(ctx, body)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		if !temporary(err) || attempt >= retries {
			break
		}
		delay := retryAfter
		if delay <= 0 {
			delay = min(time.Second<<attempt, 30*time.Second)
		}
		if err := wait(ctx, delay); err != nil {
			return Response{}, err
		}
	}
	return Response{}, lastErr
}

func (c *Client) do(ctx context.Context, body []byte) (Response, time.Duration, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Response{}, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return Response{}, 0, &networkError{err}
	}
	defer httpResp.Body.Close()
	data, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return Response{}, 0, &networkError{err}
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode > 299 {
		var retryAfter time.Duration
		if s, err := strconv.Atoi(httpResp.Header.Get("Retry-After")); err == nil && s > 0 {
			retryAfter = min(time.Duration(s)*time.Second, time.Minute)
		}
		return Response{}, retryAfter, &APIError{Status: httpResp.StatusCode, Message: errorMessage(data)}
	}
	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string          `json:"finish_reason"`
			Message      json.RawMessage `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	// The API can send blank lines first to keep the connection open. The
	// JSON decoder skips them.
	if err := json.Unmarshal(data, &parsed); err != nil {
		return Response{}, 0, fmt.Errorf("decoding the DeepSeek reply: %w", err)
	}
	if len(parsed.Choices) == 0 || len(parsed.Choices[0].Message) == 0 {
		return Response{}, 0, errors.New("the DeepSeek reply has no choices")
	}
	choice := parsed.Choices[0]
	var msg struct {
		Content          string     `json:"content"`
		ReasoningContent string     `json:"reasoning_content"`
		ToolCalls        []ToolCall `json:"tool_calls"`
	}
	if err := json.Unmarshal(choice.Message, &msg); err != nil {
		return Response{}, 0, fmt.Errorf("decoding the DeepSeek message: %w", err)
	}
	return Response{
		Raw:              choice.Message,
		Content:          msg.Content,
		ReasoningContent: msg.ReasoningContent,
		ToolCalls:        msg.ToolCalls,
		FinishReason:     choice.FinishReason,
		Model:            parsed.Model,
		Usage:            parsed.Usage,
	}, 0, nil
}

// networkError marks a failure to send the request or to read the reply.
type networkError struct{ err error }

func (e *networkError) Error() string { return "DeepSeek API: " + e.err.Error() }
func (e *networkError) Unwrap() error { return e.err }

func temporary(err error) bool {
	var netErr *networkError
	if errors.As(err, &netErr) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case 408, 429, 500, 502, 503, 504:
			return true
		}
	}
	return false
}

// errorMessage returns the message of an API error body, or the body itself.
func errorMessage(data []byte) string {
	var doc struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &doc); err == nil && doc.Error.Message != "" {
		return doc.Error.Message
	}
	text := strings.TrimSpace(string(data))
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	if text == "" {
		return "(empty body)"
	}
	return text
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
