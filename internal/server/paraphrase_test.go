package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-service/internal/config"
	"ai-service/internal/llm"
)

// failingClient is a model client whose provider answers with an error.
type failingClient struct{}

func (failingClient) Stream(context.Context, string, func(string)) llm.Result {
	return llm.Result{Code: "http-503", Message: "Claude error (HTTP 503): busy"}
}

func TestParaphraseAnswersWithTheTextAlone(t *testing.T) {
	claude := &memoirRecorder{reply: "\n  I went home before the rain did.\n"}
	sol := &memoirRecorder{reply: "sol"}
	s := &Server{
		cfg:                 config.Config{ParaphraseProvider: config.ProviderClaude},
		paraphraseProviders: []string{config.ProviderClaude, config.ProviderOpenRouter},
		paraphraseLLMs:      map[string]llm.Streamer{config.ProviderClaude: claude, config.ProviderOpenRouter: sol},
	}
	rec := postJSON(t, s, "/api/paraphrase", map[string]string{"content": "I go home before it rain."})
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"text":"I went home before the rain did."}` {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if p, _ := claude.prompt.Load().(string); strings.Count(p, "I go home before it rain.") != 1 {
		t.Error("the text did not reach the prompt once")
	}
	// The tray's choice answers the next one; a provider without a key is refused.
	if s.SetParaphraseProvider(config.ProviderDeepgram) || !s.SetParaphraseProvider(config.ProviderOpenRouter) {
		t.Fatalf("on %q", s.ParaphraseProvider())
	}
	postJSON(t, s, "/api/paraphrase", map[string]string{"content": "x"})
	if claude.calls() != 1 || sol.calls() != 1 {
		t.Errorf("claude %d calls, sol %d; want 1 and 1", claude.calls(), sol.calls())
	}
}

func TestParaphraseRefusals(t *testing.T) {
	with := func(c llm.Streamer) *Server {
		return &Server{cfg: config.Config{ParaphraseProvider: config.ProviderClaude},
			paraphraseLLMs: map[string]llm.Streamer{config.ProviderClaude: c}}
	}
	for _, tc := range []struct {
		name, content string
		s             *Server
		status        int
		message       string
	}{
		{"blank", " \n ", with(failingClient{}), http.StatusBadRequest, "There is no text to paraphrase."},
		{"12001 curly quotes", strings.Repeat("’", 12001), with(failingClient{}), http.StatusBadRequest, "text too long (max 12000 chars)"},
		{"12000 curly quotes, no key", strings.Repeat("’", 12000), &Server{}, http.StatusServiceUnavailable,
			"Neither PARAPHRASE_CLAUDE_API_KEY nor PARAPHRASE_OPENROUTER_API_KEY is set, and no MEMOIR_ key to use instead."},
		{"provider error", "hello", with(failingClient{}), http.StatusBadGateway, "Claude error (HTTP 503): busy"},
		{"blank answer", "hello", with(&memoirRecorder{reply: " \n"}), http.StatusBadGateway, "The model returned no text. Try again."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := postJSON(t, tc.s, "/api/paraphrase", map[string]string{"content": tc.content})
			if got := decodeError(t, rec); rec.Code != tc.status || got != tc.message {
				t.Errorf("status %d error %q, want %d %q", rec.Code, got, tc.status, tc.message)
			}
		})
	}
}

// The log line names the model and the outcome, never the text; a reader who
// closed the panel is not a provider failure.
func TestParaphraseLog(t *testing.T) {
	logs := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(logs)
	defer log.SetOutput(prev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{
		cfg:            config.Config{ParaphraseProvider: config.ProviderClaude},
		paraphraseLLMs: map[string]llm.Streamer{config.ProviderClaude: leavingClient{cancel}},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/paraphrase", strings.NewReader(`{"content":"a private sentence"}`)).WithContext(ctx)
	req.Host = "127.0.0.1:8770"
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(httptest.NewRecorder(), req)
	out := logs.String()
	if !strings.Contains(out, "paraphrase[claude]: model=claude-opus-5-6") || !strings.Contains(out, "outcome=client_gone") || strings.Contains(out, "private") {
		t.Errorf("log: %s", out)
	}
}

// The OpenRouter choice is GPT-6.2 Sol at reasoning low on explain's
// endpoints; the Claude one is a plain Claude client.
func TestParaphraseClients(t *testing.T) {
	cfg := config.Config{ParaphraseClaudeAPIKey: "cl", ParaphraseOpenRouterAPIKey: "or",
		ParaphraseProviders: []string{config.ProviderClaude, config.ProviderOpenRouter}}
	m := &captureModel{reply: "ok"}
	clients := newParaphraseLLMs(cfg, &http.Client{Transport: m})
	if got := fmt.Sprintf("%T", clients[config.ProviderClaude]); got != "*llm.Claude" || len(clients) != 2 {
		t.Fatalf("clients %v", clients)
	}
	if res := clients[config.ProviderOpenRouter].Stream(context.Background(), "SAY THIS", nil); !res.OK {
		t.Fatalf("stream failed: %+v", res)
	}
	raw, _ := m.body.Load().(string)
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("request body %q: %v", raw, err)
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	routing, _ := body["provider"].(map[string]any)
	if body["model"] != "openai/gpt-6.2-sol" || reasoning["effort"] != "low" ||
		fmt.Sprint(routing["order"]) != "[openai/fast openai]" || routing["allow_fallbacks"] != false {
		t.Errorf("model %v reasoning %v provider %v", body["model"], reasoning, routing)
	}
}
