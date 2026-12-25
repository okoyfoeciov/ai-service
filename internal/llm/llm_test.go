package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTransport answers every request with the next status/body pair (the
// last pair repeats) and records the request bodies it saw.
type fakeTransport struct {
	statuses []int
	bodies   []string
	header   http.Header
	calls    atomic.Int32
	sent     []map[string]any
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	i := int(f.calls.Add(1)) - 1
	if i >= len(f.statuses) {
		i = len(f.statuses) - 1
	}
	var sent map[string]any
	b, _ := io.ReadAll(req.Body)
	_ = json.Unmarshal(b, &sent)
	f.sent = append(f.sent, sent)
	return &http.Response{
		StatusCode: f.statuses[i],
		Header:     f.header,
		Body:       io.NopCloser(strings.NewReader(f.bodies[i])),
		Request:    req,
	}, nil
}

func sse(chunks ...string) string {
	var b strings.Builder
	b.WriteString(": keep-alive\n\n")
	for _, c := range chunks {
		b.WriteString("data: " + c + "\n\n")
	}
	return b.String()
}

func run(t *testing.T, ft *fakeTransport) (string, Result) {
	t.Helper()
	c := New(Config{Provider: "Test", URL: "https://test.invalid/v1/chat/completions", APIKey: "k", Model: "m",
		Params: map[string]any{"max_tokens": 10}}, &http.Client{Transport: ft})
	var sb strings.Builder
	res := c.Stream(context.Background(), "hi", func(s string) { sb.WriteString(s) })
	return sb.String(), res
}

func TestStreamCollectsAnswerAndDropsReasoning(t *testing.T) {
	ft := &fakeTransport{statuses: []int{200}, bodies: []string{sse(
		`{"choices":[{"delta":{"reasoning":"thinking…"}}]}`,
		`{"choices":[{"delta":{"content":"Hello"}}]}`,
		`{"choices":[{"delta":{"content":", world"},"finish_reason":"stop"}]}`,
		`[DONE]`,
	)}}
	text, res := run(t, ft)
	if !res.OK || text != "Hello, world" {
		t.Fatalf("got %q %+v", text, res)
	}
	sent := ft.sent[0]
	if sent["model"] != "m" || sent["stream"] != true || sent["max_tokens"] != float64(10) {
		t.Errorf("request body %v", sent)
	}
}

func TestStreamFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
	}{
		{"error chunk", sse(`{"choices":[{"delta":{"content":"Hi"}}]}`, `{"error":{"message":"overloaded"},"choices":[{"delta":{},"finish_reason":"error"}]}`, `[DONE]`), "upstream"},
		{"token limit", sse(`{"choices":[{"delta":{"content":"{\"variants\":["},"finish_reason":"length"}]}`, `[DONE]`), "truncated"},
		{"content filter", sse(`{"choices":[{"delta":{"content":"The word means"}}]}`, `{"choices":[{"delta":{},"finish_reason":"content_filter"}]}`, `[DONE]`), "upstream"},
		{"cut off", sse(`{"choices":[{"delta":{"content":"Hi"}}]}`), "stream-cut"},
		{"empty", sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`), "empty-stream"},
		{"flat error chunk", sse(`{"choices":[{"delta":{"content":"Hi"}}]}`, `{"message":"Too many tokens","type":"too_many_tokens_error","code":"429"}`, `[DONE]`), "upstream"},
		{"string error chunk", sse(`{"choices":[{"delta":{"content":"Hi"}}]}`, `{"error":"overloaded"}`, `[DONE]`), "upstream"},
		{"200 with a JSON error body", `{"error":{"message":"model not found"}}`, "upstream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, res := run(t, &fakeTransport{statuses: []int{200}, bodies: []string{tc.body}})
			if res.OK || res.Code != tc.code {
				t.Fatalf("got %+v, want code %s", res, tc.code)
			}
		})
	}
}

// A finish_reason makes the answer whole even if the connection then breaks.
func TestStreamKeepsAnswerFinishedBeforeCut(t *testing.T) {
	ft := &fakeTransport{statuses: []int{200}, bodies: []string{"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"},\"finish_reason\":\"stop\"}]}\n\n"}}
	text, res := run(t, ft)
	if !res.OK || text != "Hi" {
		t.Fatalf("got %q %+v", text, res)
	}
}

func TestStreamRetriesBusyUpstream(t *testing.T) {
	old := retryDelays
	retryDelays = []time.Duration{0, 0}
	defer func() { retryDelays = old }()

	ft := &fakeTransport{
		statuses: []int{503, 429, 200},
		bodies:   []string{`{"error":{"message":"busy"}}`, `{"message":"slow down"}`, sse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`)},
	}
	text, res := run(t, ft)
	if !res.OK || text != "ok" || ft.calls.Load() != 3 {
		t.Fatalf("got %q %+v after %d calls", text, res, ft.calls.Load())
	}

	ft = &fakeTransport{statuses: []int{503}, bodies: []string{`{"error":{"message":"busy"}}`}}
	_, res = run(t, ft)
	if res.Code != "http-503" || !strings.Contains(res.Message, "busy") || ft.calls.Load() != 3 {
		t.Fatalf("got %+v after %d calls", res, ft.calls.Load())
	}
}

func TestStreamDoesNotRetryPastALongRetryAfter(t *testing.T) {
	ft := &fakeTransport{statuses: []int{429}, bodies: []string{`{"message":"quota"}`}, header: http.Header{"Retry-After": {"30"}}}
	_, res := run(t, ft)
	if res.Code != "http-429" || ft.calls.Load() != 1 {
		t.Fatalf("got %+v after %d calls", res, ft.calls.Load())
	}
}

func TestStreamDoesNotRetryClientErrors(t *testing.T) {
	ft := &fakeTransport{statuses: []int{401}, bodies: []string{`{"message":"Wrong API Key"}`}}
	_, res := run(t, ft)
	if res.Code != "http-401" || !strings.Contains(res.Message, "Wrong API Key") || ft.calls.Load() != 1 {
		t.Fatalf("got %+v after %d calls", res, ft.calls.Load())
	}
}

// StreamParts sends the prompt as two text blocks in order and marks only the static one for caching.
func TestStreamPartsMarksOnlyTheStaticPart(t *testing.T) {
	ft := &fakeTransport{statuses: []int{200}, bodies: []string{sse(
		`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`)}}
	c := New(Config{Provider: "Test", URL: "https://test.invalid/v1/chat/completions", APIKey: "k", Model: "m",
		Params: map[string]any{"max_tokens": 10}}, &http.Client{Transport: ft})
	var sb strings.Builder
	if res := c.StreamParts(context.Background(), "RULES", "REQUEST", func(s string) { sb.WriteString(s) }); !res.OK || sb.String() != "ok" {
		t.Fatalf("got %q %+v", sb.String(), res)
	}
	sent := ft.sent[0]
	if sent["model"] != "m" || sent["stream"] != true || sent["max_tokens"] != float64(10) {
		t.Errorf("request body %v", sent)
	}
	msgs, _ := sent["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages %v", sent["messages"])
	}
	msg, _ := msgs[0].(map[string]any)
	content, _ := msg["content"].([]any)
	if msg["role"] != "user" || len(content) != 2 {
		t.Fatalf("message %v", msg)
	}
	static, _ := content[0].(map[string]any)
	dynamic, _ := content[1].(map[string]any)
	if static["type"] != "text" || static["text"] != "RULES" || dynamic["type"] != "text" || dynamic["text"] != "REQUEST" {
		t.Errorf("blocks %v", content)
	}
	if cc, _ := static["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("static block not marked for caching: %v", static)
	}
	if _, marked := dynamic["cache_control"]; marked {
		t.Errorf("dynamic block must not be marked: %v", dynamic)
	}
}

// A retryable failure before any text is retried on the split path too.
func TestStreamPartsRetriesBusyUpstream(t *testing.T) {
	prev := retryDelays
	retryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { retryDelays = prev })
	ft := &fakeTransport{statuses: []int{503, 200}, bodies: []string{`{"error":{"message":"busy"}}`, sse(
		`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`)}}
	c := New(Config{Provider: "Test", URL: "https://test.invalid/v1/chat/completions", APIKey: "k", Model: "m"},
		&http.Client{Transport: ft})
	if res := c.StreamParts(context.Background(), "RULES", "REQUEST", nil); !res.OK || ft.calls.Load() != 2 {
		t.Fatalf("res %+v after %d calls", res, ft.calls.Load())
	}
}
