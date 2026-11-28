package deepseek

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const okBody = `

{"model":"deepseek-v4-pro","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","reasoning_content":"plan it","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_command","arguments":"{\"CommandLine\": \"ax ssh t\"}"}}],"extra_field":1}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_cache_hit_tokens":4}}`

func newClient(t *testing.T, h http.HandlerFunc) (*Client, *[]time.Duration) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	var waits []time.Duration
	c := &Client{BaseURL: srv.URL + "/", APIKey: "sk-test", Wait: func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}}
	return c, &waits
}

func TestCompleteSendsAndParses(t *testing.T) {
	var got struct {
		Path, Auth string
		Body       map[string]any
	}
	c, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		got.Path, got.Auth = r.URL.Path, r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &got.Body)
		_, _ = io.WriteString(w, okBody)
	})
	assistant := json.RawMessage(`{"role":"assistant","content":"","reasoning_content":"keep me","tool_calls":[]}`)
	resp, err := c.Complete(context.Background(), Request{
		Model:           ModelPro,
		Messages:        []json.RawMessage{Message{Role: RoleUser, Content: "hi"}.Raw(), assistant},
		ReasoningEffort: "low",
		ResponseFormat:  JSONObject,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/chat/completions" || got.Auth != "Bearer sk-test" {
		t.Errorf("request path %q, auth %q", got.Path, got.Auth)
	}
	msgs := got.Body["messages"].([]any)
	if msgs[1].(map[string]any)["reasoning_content"] != "keep me" {
		t.Errorf("the assistant message lost its reasoning_content: %v", msgs[1])
	}
	if got.Body["reasoning_effort"] != "low" || got.Body["response_format"].(map[string]any)["type"] != "json_object" {
		t.Errorf("request body = %v", got.Body)
	}
	if _, has := got.Body["tools"]; has {
		t.Error("a request without tools must not send the tools field")
	}
	if resp.FinishReason != "tool_calls" || resp.ReasoningContent != "plan it" || resp.Model != ModelPro {
		t.Errorf("response = %+v", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_1" || resp.ToolCalls[0].Function.Name != "run_command" {
		t.Errorf("tool calls = %+v", resp.ToolCalls)
	}
	if !strings.Contains(string(resp.Raw), `"extra_field":1`) || !strings.Contains(string(resp.Raw), `"reasoning_content":"plan it"`) {
		t.Errorf("Raw must be the unchanged message, got %s", resp.Raw)
	}
	if resp.Usage.TotalTokens != 15 || resp.Usage.CacheHitTokens != 4 {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

func TestCompleteRetriesTemporaryErrors(t *testing.T) {
	calls := 0
	c, waits := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = io.WriteString(w, okBody)
		}
	})
	if _, err := c.Complete(context.Background(), Request{Model: ModelFlash}); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
	if len(*waits) != 2 || (*waits)[0] != time.Second || (*waits)[1] != 7*time.Second {
		t.Errorf("waits = %v, want [1s 7s]", *waits)
	}
}

func TestCompleteDoesNotRetryBadRequest(t *testing.T) {
	calls := 0
	c, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"reasoning_content is missing","type":"invalid_request_error"}}`)
	})
	_, err := c.Complete(context.Background(), Request{Model: ModelFlash})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Message != "reasoning_content is missing" {
		t.Fatalf("err = %v, want an APIError with the API message", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
}

func TestCompleteGivesUp(t *testing.T) {
	calls := 0
	c, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	})
	c.MaxRetries = 2
	_, err := c.Complete(context.Background(), Request{Model: ModelFlash})
	if err == nil || calls != 3 {
		t.Fatalf("err = %v, calls = %d, want an error after 3 calls", err, calls)
	}
}

func TestCompleteNeedsKeyAndChoices(t *testing.T) {
	if _, err := (&Client{}).Complete(context.Background(), Request{}); err == nil || !strings.Contains(err.Error(), "DEEPSEEK_API_KEY") {
		t.Errorf("err = %v, want a message about DEEPSEEK_API_KEY", err)
	}
	c, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[]}`)
	})
	if _, err := c.Complete(context.Background(), Request{Model: ModelFlash}); err == nil {
		t.Error("a reply with no choices must be an error")
	}
}

func TestCompleteStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c, _ := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := c.Complete(ctx, Request{Model: ModelFlash}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
