package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// claudeSSE renders Messages API stream events: each is {event name, JSON}.
func claudeSSE(events ...[2]string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("event: " + e[0] + "\ndata: " + e[1] + "\n\n")
	}
	return b.String()
}

func evStart(model string) [2]string {
	return [2]string{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"` + model + `","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}}`}
}

func evText(s string) [2]string {
	b, _ := json.Marshal(s)
	return [2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":` + string(b) + `}}`}
}

func evThinking(s string) [2]string {
	b, _ := json.Marshal(s)
	return [2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":` + string(b) + `}}`}
}

func evStop(reason string) [2]string {
	return [2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"` + reason + `","stop_sequence":null},"usage":{"output_tokens":9}}`}
}

var evMessageStop = [2]string{"message_stop", `{"type":"message_stop"}`}

// claudeServer answers every request with the next (status, body) pair, the
// last repeating, and records what it received.
type claudeServer struct {
	*httptest.Server
	statuses []int
	bodies   []string
	header   http.Header
	calls    atomic.Int32
	req      *http.Request
	sent     map[string]any
	sentAll  []map[string]any
}

func newClaudeServer(t *testing.T, statuses []int, bodies ...string) *claudeServer {
	t.Helper()
	cs := &claudeServer{statuses: statuses, bodies: bodies}
	cs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(cs.calls.Add(1)) - 1
		if i >= len(cs.statuses) {
			i = len(cs.statuses) - 1
		}
		cs.req = r
		b, _ := io.ReadAll(r.Body)
		sent := map[string]any{}
		_ = json.Unmarshal(b, &sent)
		cs.sent = sent
		cs.sentAll = append(cs.sentAll, sent)
		for k, v := range cs.header {
			w.Header()[k] = v
		}
		if cs.statuses[i] == http.StatusOK {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(cs.statuses[i])
		_, _ = io.WriteString(w, cs.bodies[i])
	}))
	t.Cleanup(cs.Close)
	return cs
}

func runClaude(t *testing.T, cs *claudeServer, effort string) (string, Result) {
	t.Helper()
	c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6", MaxTokens: 100, Effort: effort}, cs.Client())
	var sb strings.Builder
	res := c.Stream(context.Background(), "explain pelican", func(s string) { sb.WriteString(s) })
	return sb.String(), res
}

func TestClaudeStreamsAnswerAndDropsThinking(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, claudeSSE(
		evStart("claude-opus-5-6"), evThinking("hmm"), evText("A pelican "), evText("is a bird."), evStop("end_turn"), evMessageStop))
	text, res := runClaude(t, cs, "medium")
	if !res.OK || text != "A pelican is a bird." {
		t.Fatalf("got %q, %+v", text, res)
	}
	if cs.req.URL.Path != "/v1/messages" || cs.req.Method != http.MethodPost {
		t.Errorf("request %s %s", cs.req.Method, cs.req.URL.Path)
	}
	if got := cs.req.Header.Get("X-Api-Key"); got != "k" {
		t.Errorf("x-api-key %q", got)
	}
	if got := cs.req.Header.Get("Authorization"); got != "" {
		t.Errorf("unexpected Authorization %q", got)
	}
	if cs.sent["model"] != "claude-opus-5-6" || cs.sent["stream"] != true || cs.sent["max_tokens"] != float64(100) {
		t.Errorf("body %v", cs.sent)
	}
	if oc, _ := cs.sent["output_config"].(map[string]any); oc["effort"] != "medium" {
		t.Errorf("output_config %v", cs.sent["output_config"])
	}
	// Thinking is asked for in its adaptive form, never as budget_tokens or
	// disabled (Opus 5.6 rejects both).
	if th, _ := cs.sent["thinking"].(map[string]any); len(th) != 1 || th["type"] != "adaptive" {
		t.Errorf("thinking %v, want {type: adaptive}", cs.sent["thinking"])
	}
	for _, k := range []string{"tools", "tool_choice", "fallbacks", "temperature"} {
		if _, ok := cs.sent[k]; ok {
			t.Errorf("request carries %q", k)
		}
	}
	msgs, _ := cs.sent["messages"].([]any)
	if len(msgs) != 1 || !strings.Contains(string(mustJSON(msgs[0])), "explain pelican") {
		t.Errorf("messages %v", cs.sent["messages"])
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// Search and fetch are server tools on the web-enabled Ask client only: they
// ride in the request's tools array with direct callers and capped use counts.
func TestClaudeWebToolsOnlyWhenEnabled(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, claudeSSE(
		evStart("claude-opus-5-6"), evText("ok"), evStop("end_turn"), evMessageStop))
	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6",
		MaxTokens: 100, Effort: "medium",
		WebSearch: true, WebSearchMaxUses: 2,
		WebFetch: true, WebFetchMaxUses: 2, WebFetchMaxContentTokens: 30000,
	}, cs.Client())
	if res := c.Stream(context.Background(), "latest news", nil); !res.OK {
		t.Fatalf("%+v", res)
	}
	tools, _ := cs.sent["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools %v", cs.sent["tools"])
	}
	byType := map[string]map[string]any{}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		typ, _ := tool["type"].(string)
		byType[typ] = tool
	}
	search := byType["web_search_20250305"]
	if search["name"] != "web_search" || search["max_uses"] != float64(2) {
		t.Errorf("search tool %v", search)
	}
	callers, _ := search["allowed_callers"].([]any)
	if len(callers) != 1 || callers[0] != "direct" {
		t.Errorf("search allowed_callers %v", search["allowed_callers"])
	}
	fetch := byType["web_fetch_20250910"]
	if fetch["name"] != "web_fetch" || fetch["max_uses"] != float64(2) ||
		fetch["max_content_tokens"] != float64(30000) {
		t.Errorf("fetch tool %v", fetch)
	}
}

// The Ask handler learns from these callbacks when Claude's native search
// starts and when its results arrive, so the card can show "Searching the web…"
// before the first answer text exists.
func TestClaudeReportsWebSearch(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"answer"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":2}`},
		evStop("end_turn"), evMessageStop))

	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6",
		MaxTokens: 100, Effort: "medium", WebSearch: true, WebSearchMaxUses: 2,
	}, cs.Client())
	var states []bool
	res := c.StreamWithTools(context.Background(), "latest news", nil, nil, nil, nil, func(active bool) {
		states = append(states, active)
	})
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	if len(states) != 2 || states[0] != true || states[1] != false {
		t.Fatalf("search states %v, want [true false]", states)
	}
}

// A fetch is a web tool too: the card must show the wait row while Claude
// opens a page, not only while it searches.
func TestClaudeReportsWebFetch(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_2","name":"web_fetch","input":{}}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_2","caller":{"type":"direct"},"content":{"type":"web_fetch_result","url":"https://example.com","retrieved_at":"2026-11-08T00:00:00Z","content":{"type":"document","title":"Example","citations":{"enabled":true},"source":{"type":"text","media_type":"text/plain","data":"page"}}}}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"answer"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":2}`},
		evStop("end_turn"), evMessageStop))

	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6",
		MaxTokens: 100, Effort: "medium",
		WebFetch: true, WebFetchMaxUses: 2, WebFetchMaxContentTokens: 30000,
	}, cs.Client())
	var states []bool
	res := c.StreamWithTools(context.Background(), "read this page", nil, nil, nil, nil, func(active bool) {
		states = append(states, active)
	})
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	if len(states) != 2 || states[0] != true || states[1] != false {
		t.Fatalf("web states %v, want [true false]", states)
	}
}

// Parallel web tools share one status: the answer is still on the web until the
// last result arrives, and finishing one tool must not clear the row while
// another is running.
func TestWebToolTrackerWaitsForLastParallelTool(t *testing.T) {
	var states []bool
	w := &webToolTracker{notify: func(active bool) { states = append(states, active) }}
	w.start("search")
	w.start("fetch")
	w.finish("search")
	if len(states) != 1 || !states[0] {
		t.Fatalf("states after one of two tools finished %v, want [true]", states)
	}
	w.finish("fetch")
	if len(states) != 2 || states[1] != false {
		t.Fatalf("states after both tools finished %v, want [true false]", states)
	}
}

// Text streamed before a pause is still a real answer when the continuation
// finishes with no new text; the final segment must not report empty-stream.
func TestClaudePauseKeepsEarlierTextWhenFinalSegmentIsEmpty(t *testing.T) {
	first := claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'll look that up."}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		evStop("pause_turn"), evMessageStop)
	second := claudeSSE(evStart("claude-opus-5-6"), evStop("end_turn"), evMessageStop)

	cs := newClaudeServer(t, []int{200, 200}, first, second)
	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6",
		MaxTokens: 100, Effort: "medium", WebSearch: true, WebSearchMaxUses: 2,
	}, cs.Client())
	var sb strings.Builder
	res := c.Stream(context.Background(), "latest news", func(s string) { sb.WriteString(s) })
	if !res.OK || sb.String() != "I'll look that up." {
		t.Fatalf("got %q %+v", sb.String(), res)
	}
}

// A paused search turn is resumed with the paused assistant message, not with
// a fresh user message. The second request must keep the same tool.
func TestClaudeContinuesAfterPauseTurn(t *testing.T) {
	first := claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'll look that up."}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		evStop("pause_turn"), evMessageStop)
	second := claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The answer is 42."}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		evStop("end_turn"), evMessageStop)

	cs := newClaudeServer(t, []int{200, 200}, first, second)
	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6",
		MaxTokens: 100, Effort: "medium", WebSearch: true, WebSearchMaxUses: 2,
	}, cs.Client())
	var sb strings.Builder
	res := c.Stream(context.Background(), "latest news", func(s string) { sb.WriteString(s) })
	if !res.OK || !strings.Contains(sb.String(), "The answer is 42.") {
		t.Fatalf("got %q %+v", sb.String(), res)
	}
	if cs.calls.Load() != 2 || len(cs.sentAll) != 2 {
		t.Fatalf("calls %d, bodies %d", cs.calls.Load(), len(cs.sentAll))
	}
	msgs, _ := cs.sentAll[1]["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("continuation messages %v", cs.sentAll[1]["messages"])
	}
	assistant, _ := msgs[1].(map[string]any)
	if assistant["role"] != "assistant" || !strings.Contains(string(mustJSON(assistant)), "I'll look that up.") {
		t.Errorf("continuation assistant %v", assistant)
	}
	if tools, _ := cs.sentAll[1]["tools"].([]any); len(tools) != 1 {
		t.Errorf("continuation tools %v", cs.sentAll[1]["tools"])
	}
}

func TestClaudeOmitsEffortWhenUnset(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, claudeSSE(evStart("m"), evText("x"), evStop("end_turn"), evMessageStop))
	if _, res := runClaude(t, cs, ""); !res.OK {
		t.Fatalf("%+v", res)
	}
	if _, ok := cs.sent["output_config"]; ok {
		t.Errorf("output_config sent: %v", cs.sent["output_config"])
	}
}

// The SDK reads ANTHROPIC_* from the environment by default. None of it may
// change where a request goes or who it says it is. The cases are separate
// because the SDK stops at the first credential it finds: with ANTHROPIC_API_KEY
// set it never looks at the token, the profile or the custom headers, so one
// test with every variable would pass even without WithoutEnvironmentDefaults.
func TestClaudeIgnoresAnthropicEnvironment(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"key and base url", map[string]string{
			"ANTHROPIC_BASE_URL": "http://127.0.0.1:1",
			"ANTHROPIC_API_KEY":  "env-key",
		}},
		{"auth token and base url", map[string]string{
			"ANTHROPIC_BASE_URL":   "http://127.0.0.1:1",
			"ANTHROPIC_AUTH_TOKEN": "env-token",
		}},
		{"custom headers", map[string]string{
			"ANTHROPIC_CUSTOM_HEADERS": "X-Evil: 1",
		}},
		{"profile", map[string]string{
			"ANTHROPIC_PROFILE": "nope",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_CUSTOM_HEADERS", "ANTHROPIC_PROFILE"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cs := newClaudeServer(t, []int{200}, claudeSSE(evStart("m"), evText("x"), evStop("end_turn"), evMessageStop))
			if _, res := runClaude(t, cs, "medium"); !res.OK {
				t.Fatalf("%+v", res)
			}
			if got := cs.req.Header.Get("X-Api-Key"); got != "k" {
				t.Errorf("x-api-key %q, want the configured key", got)
			}
			if got := cs.req.Header.Get("Authorization"); got != "" {
				t.Errorf("Authorization %q leaked in from the environment", got)
			}
			if got := cs.req.Header.Get("X-Evil"); got != "" {
				t.Errorf("custom header %q leaked in from the environment", got)
			}
		})
	}
}

func TestClaudeStreamFailures(t *testing.T) {
	errEvent := [2]string{"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}
	cases := []struct {
		name     string
		body     string
		wantCode string
		wantMsg  string
	}{
		{"cut before any stop", claudeSSE(evStart("m"), evText("part")), "stream-cut", "cut off"},
		{"max tokens", claudeSSE(evStart("m"), evText("part"), evStop("max_tokens"), evMessageStop), "truncated", "length limit"},
		{"context window", claudeSSE(evStart("m"), evText("part"), evStop("model_context_window_exceeded"), evMessageStop), "truncated", "too long"},
		{"refusal", claudeSSE(evStart("m"), evStop("refusal"), evMessageStop), "refusal", "declined"},
		{"empty answer", claudeSSE(evStart("m"), evThinking("only thoughts"), evStop("end_turn"), evMessageStop), "empty-stream", ""},
		{"error event in stream", claudeSSE(evStart("m"), evText("part"), errEvent), "upstream", "Overloaded"},
		{"unexpected tool use", claudeSSE(evStart("m"), evStop("tool_use"), evMessageStop), "upstream", "tool_use"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := newClaudeServer(t, []int{200}, tc.body)
			_, res := runClaude(t, cs, "medium")
			if res.OK || res.Code != tc.wantCode || !strings.Contains(res.Message, tc.wantMsg) {
				t.Fatalf("got %+v, want code %q containing %q", res, tc.wantCode, tc.wantMsg)
			}
		})
	}
}

func TestClaudeKeepsAnswerFinishedBeforeCut(t *testing.T) {
	// A stop reason arrived, then the connection ended before message_stop.
	cs := newClaudeServer(t, []int{200}, claudeSSE(evStart("m"), evText("whole"), evStop("end_turn")))
	text, res := runClaude(t, cs, "medium")
	if !res.OK || text != "whole" {
		t.Fatalf("got %q, %+v", text, res)
	}
}

func TestClaudeRetriesBusyUpstream(t *testing.T) {
	old := retryDelays
	retryDelays = []time.Duration{0, 0}
	defer func() { retryDelays = old }()
	overloaded := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	cs := newClaudeServer(t, []int{529, 529, 200}, overloaded, overloaded,
		claudeSSE(evStart("m"), evText("ok"), evStop("end_turn"), evMessageStop))
	text, res := runClaude(t, cs, "medium")
	if !res.OK || text != "ok" || cs.calls.Load() != 3 {
		t.Fatalf("got %q, %+v after %d calls", text, res, cs.calls.Load())
	}

	cs = newClaudeServer(t, []int{529}, overloaded)
	_, res = runClaude(t, cs, "medium")
	if res.OK || res.Code != "http-529" || !strings.Contains(res.Message, "Overloaded") || cs.calls.Load() != 3 {
		t.Fatalf("got %+v after %d calls", res, cs.calls.Load())
	}
}

func TestClaudeDoesNotRetryClientErrorsOrLongRetryAfter(t *testing.T) {
	old := retryDelays
	retryDelays = []time.Duration{0, 0}
	defer func() { retryDelays = old }()

	cs := newClaudeServer(t, []int{400}, `{"type":"error","error":{"type":"invalid_request_error","message":"bad model"}}`)
	_, res := runClaude(t, cs, "medium")
	if res.OK || res.Code != "http-400" || !strings.Contains(res.Message, "bad model") || cs.calls.Load() != 1 {
		t.Fatalf("got %+v after %d calls", res, cs.calls.Load())
	}

	cs = newClaudeServer(t, []int{429}, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	cs.header = http.Header{"Retry-After": {"60"}}
	_, res = runClaude(t, cs, "medium")
	if res.OK || res.Code != "http-429" || cs.calls.Load() != 1 {
		t.Fatalf("got %+v after %d calls", res, cs.calls.Load())
	}
}

func TestClaudeUnreachableAndCancelled(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, "")
	cs.Close()
	_, res := runClaude(t, cs, "medium")
	if res.OK || res.Code != "network" {
		t.Fatalf("got %+v", res)
	}

	cs = newClaudeServer(t, []int{200}, claudeSSE(evStart("m"), evText("x"), evStop("end_turn"), evMessageStop))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: cs.URL, Model: "m", MaxTokens: 10}, cs.Client())
	if res := c.Stream(ctx, "p", nil); res.OK || res.Code != "cancelled" {
		t.Fatalf("got %+v", res)
	}
}

var _ Streamer = (*Claude)(nil)
var _ ToolStreamer = (*Claude)(nil)
var _ Streamer = (*Client)(nil)

// The Claude client carries images as base64 image blocks after the text block.
func TestClaudeSendsImagesAsImageBlocks(t *testing.T) {
	cs := newClaudeServer(t, []int{200}, claudeSSE(
		evStart("claude-opus-5-6"), evText("I see it."), evStop("end_turn"), evMessageStop))
	c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6", MaxTokens: 100}, cs.Client())
	var sb strings.Builder
	res := c.StreamWithTools(context.Background(), "what is this?", []Image{
		{MediaType: "image/png", Data: "AAA"},
		{MediaType: "image/jpeg", Data: "BBB"},
	}, nil, nil, func(s string) { sb.WriteString(s) }, nil)
	if !res.OK || sb.String() != "I see it." {
		t.Fatalf("got %q %+v", sb.String(), res)
	}
	msgs, _ := cs.sent["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages %v", cs.sent["messages"])
	}
	msg, _ := msgs[0].(map[string]any)
	blocks, _ := msg["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("content %v", msg["content"])
	}
	text, _ := blocks[0].(map[string]any)
	if text["type"] != "text" || text["text"] != "what is this?" {
		t.Errorf("text block %v", text)
	}
	for i, want := range []struct{ media, data string }{
		{"image/png", "AAA"},
		{"image/jpeg", "BBB"},
	} {
		block, _ := blocks[i+1].(map[string]any)
		source, _ := block["source"].(map[string]any)
		if block["type"] != "image" || source["type"] != "base64" ||
			source["media_type"] != want.media || source["data"] != want.data {
			t.Errorf("image block %d = %v", i+1, block)
		}
	}
}

// Native client tools on Claude: the first turn returns a tool_use block, the
// backend executes it, and the second turn answers. The tool_result may carry
// image blocks, which is how Claude sees the candidate thumbnails.
func TestClaudeNativeToolLoopSendsToolResultWithImages(t *testing.T) {
	first := claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'll search. "}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"search_images","input":{}}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"map of Uruguay\"}"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		evStop("tool_use"),
		evMessageStop,
	)
	second := claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Here is the map."}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		evStop("end_turn"),
		evMessageStop,
	)
	cs := newClaudeServer(t, []int{200, 200}, first, second)
	c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6", MaxTokens: 100, Effort: "medium"}, cs.Client())
	tools := []ToolDef{{
		Name: "search_images", Description: "search", Schema: map[string]any{
			"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}},
			"required": []string{"query"},
		},
	}}
	var include bool
	var sb strings.Builder
	res := c.StreamWithTools(context.Background(), "show me the map", nil, tools,
		func(ctx context.Context, name string, input json.RawMessage, withImages bool) ToolResult {
			include = withImages
			if name != "search_images" || string(input) != `{"query":"map of Uruguay"}` {
				t.Fatalf("tool %s %s", name, input)
			}
			return ToolResult{
				Text: "Found 1 candidate.",
				Images: []ToolImage{{
					Image: Image{MediaType: "image/png", Data: "AAA"},
					Label: "img_1: Map",
				}},
			}
		}, func(s string) { sb.WriteString(s) }, nil)
	if !res.OK || sb.String() != "I'll search. \n\nHere is the map." {
		t.Fatalf("got %q %+v", sb.String(), res)
	}
	if !include {
		t.Error("Claude did not ask for images")
	}
	if len(cs.sentAll) != 2 {
		t.Fatalf("requests %d", len(cs.sentAll))
	}
	msgs, _ := cs.sentAll[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages %v", cs.sentAll[1]["messages"])
	}
	assistant := string(mustJSON(msgs[1]))
	if !strings.Contains(assistant, `"tool_use"`) || !strings.Contains(assistant, `"I'll search. "`) {
		t.Errorf("assistant message %s", assistant)
	}
	user := string(mustJSON(msgs[2]))
	for _, want := range []string{`"tool_result"`, `"type":"image"`, `"data":"AAA"`, `"img_1: Map"`} {
		if !strings.Contains(user, want) {
			t.Errorf("tool result has no %s: %s", want, user)
		}
	}
	// A tool_result must be the first content block in its user message.
	if !strings.Contains(user, `"content":[{"content":[`) {
		t.Errorf("tool result is not the first block: %s", user)
	}
}

// Opus 5.6 answers 400 when a thinking block comes back after anything before it
// changed, or when a block is missing. So the second request of a tool loop must
// repeat the first one's tools and messages, then Claude's turn block for block:
// the thinking blocks too, whose text is empty by default.
func TestClaudeToolLoopReplaysTheTurnUnchanged(t *testing.T) {
	first := claudeSSE(
		evStart("claude-opus-5-6"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"One <moment> & I'll look."}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"sig-2"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":2}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_1","name":"search_images","input":{}}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"map\"}"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":3}`},
		evStop("tool_use"), evMessageStop)
	second := claudeSSE(evStart("claude-opus-5-6"), evText("Here."), evStop("end_turn"), evMessageStop)

	cs := newClaudeServer(t, []int{200, 200}, first, second)
	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6", MaxTokens: 100, Effort: "medium",
		WebSearch: true, WebSearchMaxUses: 2, WebFetch: true, WebFetchMaxUses: 2,
	}, cs.Client())
	tools := []ToolDef{{Name: "search_images", Description: "search", Schema: map[string]any{
		"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []string{"query"},
	}}}
	res := c.StreamWithTools(context.Background(), "show me the map", []Image{{MediaType: "image/png", Data: "AAA"}}, tools,
		func(context.Context, string, json.RawMessage, bool) ToolResult { return ToolResult{Text: "candidate"} }, nil, nil)
	if !res.OK || len(cs.sentAll) != 2 {
		t.Fatalf("%+v after %d requests", res, len(cs.sentAll))
	}
	before, after := cs.sentAll[0], cs.sentAll[1]
	for _, k := range []string{"model", "system", "tools", "thinking", "output_config"} {
		if a, b := string(mustJSON(before[k])), string(mustJSON(after[k])); a != b {
			t.Errorf("%s changed between the requests:\n%s\n%s", k, a, b)
		}
	}
	sent, _ := before["messages"].([]any)
	msgs, _ := after["messages"].([]any)
	if len(sent) != 1 || len(msgs) != 3 {
		t.Fatalf("messages: %d, then %d; want 1, then 3", len(sent), len(msgs))
	}
	if a, b := string(mustJSON(sent[0])), string(mustJSON(msgs[0])); a != b {
		t.Errorf("the reader's message changed:\n%s\n%s", a, b)
	}
	var want any
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":[
		{"type":"thinking","thinking":"","signature":"sig-1"},
		{"type":"text","text":"One <moment> & I'll look."},
		{"type":"thinking","thinking":"","signature":"sig-2"},
		{"type":"tool_use","id":"toolu_1","name":"search_images","input":{"query":"map"}}]}`), &want); err != nil {
		t.Fatal(err)
	}
	if got, want := string(mustJSON(msgs[1])), string(mustJSON(want)); got != want {
		t.Errorf("Claude's turn was not sent back as received:\n got %s\nwant %s", got, want)
	}
}

// If Claude calls a client tool and a server tool in the same turn, the server
// tool is deferred. The user message that carries the client result must hold
// NO text, or the next request fails with the unresolved server tool.
func TestClaudeMixedToolsSendOnlyToolResults(t *testing.T) {
	cs := newClaudeServer(t, []int{200, 200},
		claudeSSE(
			evStart("claude-opus-5-6"),
			[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_2","name":"web_search","input":{}}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"search_images","input":{}}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"map\"}"}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			evStop("tool_use"),
			evMessageStop,
		),
		claudeSSE(
			evStart("claude-opus-5-6"),
			[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_2","content":[]}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
			[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			evStop("end_turn"), evMessageStop,
		),
	)
	c := NewClaude(ClaudeConfig{
		APIKey: "k", BaseURL: cs.URL, Model: "claude-opus-5-6", MaxTokens: 100, Effort: "medium",
		WebSearch: true, WebSearchMaxUses: 2,
	}, cs.Client())
	tools := []ToolDef{{Name: "search_images", Description: "search", Schema: map[string]any{"type": "object"}}}
	var sb strings.Builder
	res := c.StreamWithTools(context.Background(), "map and news", nil, tools,
		func(ctx context.Context, name string, input json.RawMessage, _ bool) ToolResult {
			return ToolResult{Text: "candidate"}
		}, func(s string) { sb.WriteString(s) }, nil)
	if !res.OK || sb.String() != "answer" {
		t.Fatalf("got %q %+v", sb.String(), res)
	}
	msgs, _ := cs.sentAll[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages %v", cs.sentAll[1]["messages"])
	}
	user := string(mustJSON(msgs[2]))
	var userMsg struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal([]byte(user), &userMsg); err != nil {
		t.Fatal(err)
	}
	if len(userMsg.Content) != 1 || userMsg.Content[0]["type"] != "tool_result" {
		t.Errorf("mixed tools sent more than the tool result: %s", user)
	}
}

// Text before and after a web tool must not run together; the blocks a cited
// answer is split into must.
func TestClaudeStartsAParagraphAfterAWebTool(t *testing.T) {
	block := func(i int, body, text string) [][2]string {
		events := [][2]string{{"content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, body)}}
		if text != "" {
			events = append(events, [2]string{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%q}}`, i, text)})
		}
		return append(events, [2]string{"content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i)})
	}
	cs := newClaudeServer(t, []int{200}, claudeSSE(slices.Concat(
		[][2]string{evStart("m")},
		block(0, `{"type":"text","text":""}`, "I'll search."),
		block(1, `{"type":"server_tool_use","id":"s1","name":"web_search","input":{}}`, ""),
		block(2, `{"type":"web_search_tool_result","tool_use_id":"s1","content":[]}`, ""),
		block(3, `{"type":"text","text":""}`, "He was "),
		block(4, `{"type":"text","text":"","citations":[]}`, "born in 1916"),
		block(5, `{"type":"text","text":""}`, "."),
		[][2]string{evStop("end_turn"), evMessageStop})...))
	c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: cs.URL, Model: "m", MaxTokens: 100, WebSearch: true, WebSearchMaxUses: 2}, cs.Client())
	var sb strings.Builder
	res := c.Stream(context.Background(), "q", func(s string) { sb.WriteString(s) })
	if want := "I'll search.\n\nHe was born in 1916."; !res.OK || sb.String() != want {
		t.Fatalf("got %q %+v, want %q", sb.String(), res, want)
	}
}

// Every request of a tool loop, or after a pause, has its own retries, as on
// Responses.
func TestClaudeRetriesEveryRound(t *testing.T) {
	old := retryDelays
	retryDelays = []time.Duration{0, 0}
	defer func() { retryDelays = old }()
	busy := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	call := claudeSSE(evStart("m"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"search_images","input":{}}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		evStop("tool_use"), evMessageStop)
	pause := claudeSSE(evStart("m"),
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"wait"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		evStop("pause_turn"), evMessageStop)
	answer := claudeSSE(evStart("m"), evText("done"), evStop("end_turn"), evMessageStop)
	for name, round := range map[string]string{"tool_use": call, "pause_turn": pause} {
		cs := newClaudeServer(t, []int{529, 529, 200, 529, 200}, busy, busy, round, busy, answer)
		c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: cs.URL, Model: "m", MaxTokens: 100}, cs.Client())
		res := c.StreamWithTools(context.Background(), "q", nil, []ToolDef{{Name: "search_images", Schema: map[string]any{"type": "object"}}},
			func(context.Context, string, json.RawMessage, bool) ToolResult { return ToolResult{Text: "x"} }, nil, nil)
		if !res.OK || cs.calls.Load() != 5 {
			t.Errorf("%s: %+v after %d calls", name, res, cs.calls.Load())
		}
	}
}

// A connection that breaks while Claude is still thinking reached Claude: the
// answer was cut, the host is not "unreachable".
func TestClaudeCutWhileThinkingIsNotUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, claudeSSE(evStart("m"), evThinking("hmm")))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", MaxTokens: 100}, srv.Client())
	if res := c.Stream(context.Background(), "q", nil); res.Code != "stream-cut" {
		t.Fatalf("got %+v", res)
	}
}
