// Package server is the HTTP layer: stdlib net/http routing and handlers.
// It serves no UI, only JSON, SSE and /api/live's binary frames. The clients live in ~/comart (the
// desktop app, and the Chrome extension in chrome/) and ~/cairn; README.md
// has the routes and the security model.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ai-service/internal/brave"
	"ai-service/internal/config"
	"ai-service/internal/llm"
	"ai-service/internal/mw"
	"ai-service/internal/store"
)

type Server struct {
	cfg config.Config
	mw  *mw.Client
	// explainLLMs holds /api/explain's clients, one per configured provider;
	// explainProviders is every provider config.Load found, and
	// explainProvider is the one the tray picked, unset until it picks
	// (providers.go). askLLMs, askProviders and askProvider do the same for
	// /api/ask, memoirLLMs, memoirProviders and memoirProvider for
	// /api/memoir/check, and the paraphrase ones for /api/paraphrase.
	explainLLMs      map[string]llm.Streamer
	explainProviders []string
	explainProvider  atomic.Value // string
	askLLMs          map[string]llm.ToolStreamer
	askProviders     []string
	askProvider      atomic.Value // string
	memoirLLMs       map[string]llm.Streamer
	memoirProviders  []string
	memoirProvider   atomic.Value // string

	paraphraseLLMs      map[string]llm.Streamer
	paraphraseProviders []string
	paraphraseProvider  atomic.Value // string

	// shots holds the transient screenshots the Ask card is using. The client
	// keeps only ids and thumbnails; the bytes are released when the card is
	// dismissed or the two-hour TTL expires.
	shots *screenshotStore
	// images is Brave's Image Search client. Nil when BRAVE_SEARCH_API_KEY is
	// unset; /api/ask then offers no image tools and behaves as before.
	images *brave.Client

	// liveProviders and liveProvider: as above, for /api/live's recognizers.
	liveProviders []string
	liveProvider  atomic.Value // string

	httpShort *http.Client // AssemblyAI's take (10 min backstop)

	// transcribeProviders and transcribeProvider: as above, for
	// /api/transcribe/stream.
	transcribeProviders []string
	transcribeProvider  atomic.Value // string

	// inflight counts running handlers, so Drain can wait for handlers that
	// http.Server.Close cut off.
	inflight sync.WaitGroup

	liveMu     sync.Mutex
	liveOpen   map[*liveOut]struct{} // the POST /api/live sessions (EndLive)
	liveClosed bool
}

// Model endpoints. OpenRouter speaks OpenAI's streaming chat completions, and
// Ask's OpenRouter choice uses its Responses API, which reports each server-side
// search and fetch as it runs (internal/llm/responses.go); Claude is the
// Messages API at its API root.
const (
	openRouterURL          = "https://openrouter.ai/api/v1/chat/completions"
	openRouterResponsesURL = "https://openrouter.ai/api/v1/responses"
	claudeURL              = "https://api.anthropic.com"
	// maxAnswerTokens bounds one answer, thinking included. Every prompt needs
	// far less; the cap only stops a runaway reply.
	maxAnswerTokens = 32000
)

// OpenRouter endpoints the OpenRouter choices may use, in order. allow_fallbacks
// is off, so a request never goes to an endpoint outside the list.
var (
	// explainSolEndpoints serves GPT-6.2 Sol from OpenAI's fast tier, and from
	// OpenAI's standard tier only if the fast one is unavailable. The fast tier
	// costs twice as much per token; on it, GPT-6.1 Sol answered about as fast
	// as Gemini did (measured 2026-11-15, not re-measured for 6.2).
	explainSolEndpoints = []string{"openai/fast", "openai"}
	// memoirTerraEndpoints serves GPT-6.1 Terra from OpenAI's flex tier (half
	// the standard price, slower and queued when OpenAI is busy), and from the
	// standard tier only if flex is unavailable. A Memoir check is not
	// interactive; Cairn and comart wait up to five minutes for it.
	memoirTerraEndpoints = []string{"openai/flex", "openai"}
	// askSolEndpoints serves Ask's GPT-6.2 Sol from OpenAI's standard tier
	// only. Explain pays double for the fast tier because its answers are
	// short and frequent; an Ask answer already waits on web search and
	// medium thinking, so the tier is not what the reader waits for.
	askSolEndpoints = []string{"openai"}
)

func New(cfg config.Config, st *store.Store) *Server {
	// Model calls have no overall timeout: a stream can run for minutes and
	// the request context cancels it.
	hc := &http.Client{}
	s := &Server{
		cfg: cfg,
		mw:  mw.New(st),
		// A take is at most two minutes (AssemblyAI's limit is 120 s), and this
		// client must outlive the whole recording plus the final answer. The
		// handler's own context is the real deadline; this is only a
		// hung-connection backstop.
		httpShort:           &http.Client{Timeout: 10 * time.Minute},
		transcribeProviders: append([]string(nil), cfg.TranscribeProviders...),
		liveProviders:       append([]string(nil), cfg.LiveProviders...),
		explainProviders:    append([]string(nil), cfg.ExplainProviders...),
		explainLLMs:         newExplainLLMs(cfg, hc),
		askProviders:        append([]string(nil), cfg.AskProviders...),
		askLLMs:             newAskLLMs(cfg, hc),
		memoirProviders:     append([]string(nil), cfg.MemoirProviders...),
		memoirLLMs:          newMemoirLLMs(cfg, hc),
		paraphraseProviders: append([]string(nil), cfg.ParaphraseProviders...),
		paraphraseLLMs:      newParaphraseLLMs(cfg, hc),
		shots:               newScreenshotStore(screenshotTTL, screenshotMaxBytes, screenshotMaxShots),
	}
	if cfg.BraveSearchAPIKey != "" {
		s.images = brave.New(cfg.BraveSearchAPIKey, hc)
	}
	return s
}

func newClaude(key, model, route string, web bool, hc *http.Client) *llm.Claude {
	return llm.NewClaude(llm.ClaudeConfig{
		APIKey:                   key,
		BaseURL:                  claudeURL,
		Model:                    model,
		MaxTokens:                maxAnswerTokens,
		Effort:                   config.ClaudeEffort,
		Route:                    route,
		WebSearch:                web,
		WebSearchMaxUses:         int64(config.ClaudeAskWebSearches),
		WebFetch:                 web,
		WebFetchMaxUses:          int64(config.ClaudeAskWebFetches),
		WebFetchMaxContentTokens: int64(config.ClaudeAskWebFetchTokens),
	}, hc)
}

func newExplainLLMs(cfg config.Config, hc *http.Client) map[string]llm.Streamer {
	clients := make(map[string]llm.Streamer, len(cfg.ExplainProviders))
	for _, provider := range cfg.ExplainProviders {
		switch provider {
		case config.ProviderClaude:
			clients[provider] = newClaude(cfg.ClaudeAPIKey, cfg.ExplainModelFor(provider), "explain", false, hc)
		case config.ProviderOpenRouter:
			// GPT-6.2 Sol. The prompt goes in two parts, so the rules are cached
			// (llm.PartsStreamer).
			clients[provider] = llm.New(llm.Config{
				Provider: "OpenRouter",
				URL:      openRouterURL,
				APIKey:   cfg.OpenRouterAPIKey,
				Model:    cfg.ExplainModelFor(provider),
				Params: map[string]any{
					"max_tokens": maxAnswerTokens,
					// exclude: the thinking still happens but is not streamed back.
					"reasoning": map[string]any{"effort": config.OpenRouterExplainReasoningEffort, "exclude": true},
					"provider":  map[string]any{"order": explainSolEndpoints, "allow_fallbacks": false},
				},
			}, hc)
		}
	}
	return clients
}

func newAskLLMs(cfg config.Config, hc *http.Client) map[string]llm.ToolStreamer {
	clients := make(map[string]llm.ToolStreamer, len(cfg.AskProviders))
	for _, provider := range cfg.AskProviders {
		switch provider {
		case config.ProviderClaude:
			clients[provider] = newClaude(cfg.AskClaudeAPIKey, cfg.AskModelFor(provider), "ask", true, hc)
		case config.ProviderOpenRouter:
			clients[provider] = newOpenRouterAsk(cfg.AskOpenRouterAPIKey, cfg.AskModelFor(provider), hc)
		}
	}
	return clients
}

// newOpenRouterAsk builds the Ask client for GPT-6.2 Sol at
// config.OpenRouterAskReasoningEffort. It carries OpenRouter's web search and
// web fetch server tools: the model may search when the question needs current
// information, and open a promising result when the search excerpts are not
// enough. Both stay on Exa (search, and Exa's Contents API for fetch), as they
// were for DeepSeek V4.1 Flash 1017 before 2026-11-18, so the caps and the
// per-request price in internal/config still describe what runs.
//
// It speaks OpenRouter's Responses API, not chat completions: only there does
// the stream say when a search or fetch starts and ends, which the card shows
// as "Searching the web…". The Responses API ignores reasoning.exclude and
// always returns reasoning items; the client drops them from the answer.
func newOpenRouterAsk(key, model string, hc *http.Client) *llm.Responses {
	params := map[string]any{
		"max_output_tokens": maxAnswerTokens,
		"reasoning": map[string]any{
			"effort": config.OpenRouterAskReasoningEffort,
		},
		"provider": map[string]any{"order": askSolEndpoints, "allow_fallbacks": false},
		"tools": []map[string]any{
			{
				"type": "openrouter:web_search",
				"parameters": map[string]any{
					"engine":      "exa",
					"max_results": config.OpenRouterAskWebResults,
					"max_uses":    config.OpenRouterAskWebSearches,
				},
			},
			{
				"type": "openrouter:web_fetch",
				"parameters": map[string]any{
					"engine":             "exa",
					"max_uses":           config.OpenRouterAskWebFetches,
					"max_content_tokens": config.OpenRouterAskWebFetchTokens,
				},
			},
		},
	}
	return llm.NewResponses(llm.Config{
		Provider: "OpenRouter",
		URL:      openRouterResponsesURL,
		APIKey:   key,
		Model:    model,
		Params:   params,
	}, hc)
}

func newMemoirLLMs(cfg config.Config, hc *http.Client) map[string]llm.Streamer {
	clients := make(map[string]llm.Streamer, len(cfg.MemoirProviders))
	for _, provider := range cfg.MemoirProviders {
		switch provider {
		case config.ProviderClaude:
			clients[provider] = newClaude(cfg.MemoirClaudeAPIKey, cfg.MemoirModelFor(provider), "memoir", false, hc)
		case config.ProviderOpenRouter:
			// GPT-6.1 Terra. The prompt is one text: checks are minutes apart,
			// so a cached prefix would rarely still be warm.
			clients[provider] = llm.New(llm.Config{
				Provider: "OpenRouter",
				URL:      openRouterURL,
				APIKey:   cfg.MemoirOpenRouterAPIKey,
				Model:    cfg.MemoirModelFor(provider),
				Params: map[string]any{
					"max_tokens": maxAnswerTokens,
					"reasoning":  map[string]any{"effort": config.OpenRouterMemoirReasoningEffort, "exclude": true},
					"provider":   map[string]any{"order": memoirTerraEndpoints, "allow_fallbacks": false},
				},
			}, hc)
		}
	}
	return clients
}

func newParaphraseLLMs(cfg config.Config, hc *http.Client) map[string]llm.Streamer {
	clients := make(map[string]llm.Streamer, len(cfg.ParaphraseProviders))
	for _, provider := range cfg.ParaphraseProviders {
		switch provider {
		case config.ProviderClaude:
			clients[provider] = newClaude(cfg.ParaphraseClaudeAPIKey, cfg.ParaphraseModelFor(provider), "paraphrase", false, hc)
		case config.ProviderOpenRouter:
			// GPT-6.2 Sol on explain's endpoints: the reader pressed a button
			// and waits for a few sentences.
			clients[provider] = llm.New(llm.Config{
				Provider: "OpenRouter",
				URL:      openRouterURL,
				APIKey:   cfg.ParaphraseOpenRouterAPIKey,
				Model:    cfg.ParaphraseModelFor(provider),
				Params: map[string]any{
					"max_tokens": maxAnswerTokens,
					"reasoning":  map[string]any{"effort": config.OpenRouterParaphraseReasoningEffort, "exclude": true},
					"provider":   map[string]any{"order": explainSolEndpoints, "allow_fallbacks": false},
				},
			}, hc)
		}
	}
	return clients
}

// Drain waits, within ctx, for the handlers still running. main calls this
// after http.Server.Shutdown (or Close), so the cache is not closed under a
// handler that Close cut off but that has not returned yet.
func (s *Server) Drain(ctx context.Context) {
	handlersDone := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(handlersDone)
	}()
	select {
	case <-handlersDone:
	case <-ctx.Done():
		log.Printf("drain timed out with request handlers still running")
	}
}

// ServeHTTP dispatches on method + path, with a plain-text "Not found"
// fallback. No auth middleware — that is the point; loopbackOnly below is a
// browser-origin check, not a login.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.inflight.Add(1)
	defer s.inflight.Done()
	if !loopbackOnly(r) {
		jsonError(w, "Forbidden.", http.StatusForbidden)
		return
	}
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && p == "/api/transcribe/stream":
		s.handleTranscribeStream(w, r)
	case r.Method == http.MethodPost && p == "/api/live":
		s.handleLive(w, r)
	case p == "/api/explain" && r.Method == http.MethodPost:
		s.handleExplain(w, r)
	case p == "/api/ask" && r.Method == http.MethodPost:
		s.handleAsk(w, r)
	case p == "/api/screenshot" && r.Method == http.MethodPost:
		s.handleScreenshot(w, r)
	case p == "/api/screenshot/release" && r.Method == http.MethodPost:
		s.handleScreenshotRelease(w, r)
	case p == "/api/pron" && r.Method == http.MethodGet:
		s.handlePron(w, r)
	case p == "/api/credits" && r.Method == http.MethodGet:
		s.handleCredits(w, r)
	case p == "/api/memoir/check" && r.Method == http.MethodPost:
		s.handleMemoirCheck(w, r)
	case p == "/api/paraphrase" && r.Method == http.MethodPost:
		s.handleParaphrase(w, r)
	case p == "/" && r.Method == http.MethodGet:
		writeRoot(w)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("Not found"))
	}
}

// loopbackOnly is the guard ServeHTTP runs before every route. Binding
// 127.0.0.1 keeps other machines out, but not pages open in this machine's
// browser: DNS rebinding could read responses, and any site can fire blind
// cross-site POSTs that bill the OpenRouter, Claude, AssemblyAI, Deepgram or
// Brave accounts. The Host and any http(s) Origin must name loopback; an absent or
// "null" Origin, or a non-web one (chrome-extension:// for comart, file:// for
// Cairn's Electron renderer), passes: loopback stays the trust boundary.
func loopbackOnly(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host != "" && !isLoopbackName(host) {
		return false
	}

	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false // no browser sends a malformed Origin
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return true
	}
	return isLoopbackName(u.Hostname())
}

// requireType answers 415 and returns false unless the request's media type
// passes ok. A browser can send a cross-site POST without a preflight only as
// text/plain, form-urlencoded or multipart, and a sandboxed iframe's "null"
// Origin gets past loopbackOnly, so demanding the clients' real types closes
// blind POSTs to the billed routes: JSON from comart and Cairn, and audio/*
// (or video/*) from comart's recorder.
func requireType(w http.ResponseWriter, r *http.Request, want string, ok func(mediaType string) bool) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ok(mt) {
		return true
	}
	jsonError(w, "Content-Type must be "+want+".", http.StatusUnsupportedMediaType)
	return false
}

func isJSON(mt string) bool { return mt == "application/json" }

func isLoopbackName(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// writeRoot answers the bare host with one line of text/plain. install.sh and
// comart's end-to-end test use it as a health check, and a bare 404 there reads
// as a broken deploy. It is deliberately not a page: no HTML, CSS, fonts or favicon. nosniff
// is what stops a browser deciding this line is markup.
func writeRoot(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	_, _ = w.Write([]byte("ai-service. No UI here — clients are comart's Chrome " +
		"extension and desktop app, and Cairn. See /api/* and the README.\n"))
}

// maxJSONBody caps the JSON request bodies of /api/explain, /api/ask,
// /api/screenshot/release, /api/memoir/check and /api/paraphrase.
const maxJSONBody = 5 * 1024 * 1024

// writeJSON serialises v as JSON with Cache-Control: no-store.
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{"error":"internal"}`)
		status = http.StatusInternalServerError
	}
	jsonHeaders(w)
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func jsonError(w http.ResponseWriter, message string, status int) {
	writeJSON(w, status, map[string]any{"error": message})
}

// jsonErrorDetail is jsonError with a provider or transport detail attached.
func jsonErrorDetail(w http.ResponseWriter, message string, status int, detail string) {
	writeJSON(w, status, map[string]any{"error": message, "detail": detail})
}

func jsonHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
}

// decodeJSON reads a JSON body of at most maxJSONBody into v. On a failure it
// has answered 413 or 400, and returns the outcome for the log; "" is success.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) (outcome string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	err := json.NewDecoder(r.Body).Decode(v)
	if err == nil {
		return ""
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		jsonError(w, "Request too large.", http.StatusRequestEntityTooLarge)
		return "too_large"
	}
	jsonError(w, "Invalid JSON.", http.StatusBadRequest)
	return "invalid_json"
}

// startSSE opens an event stream at once, not at the first event, and returns
// the function that sends one event.
func startSSE(w *statusWriter) (send func(event string, data any)) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	w.Flush()
	return func(event string, data any) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		w.Flush()
	}
}

// logError is the end of a log line for a request that failed with msg, or ""
// for one that did not.
func logError(msg string) string {
	if msg == "" {
		return ""
	}
	msg = strings.ReplaceAll(msg, "\n", " ")
	if len(msg) > 240 {
		msg = msg[:240] + "…"
	}
	return fmt.Sprintf(" error=%q", msg)
}
