package server

import (
	"cmp"
	"log"
	"net/http"
	"strings"
	"time"

	"ai-service/internal/llm"
	"ai-service/internal/prompt"
)

// AskProviders returns the configured ask providers, in the order the tray
// menu shows them. The slice is a copy.
func (s *Server) AskProviders() []string {
	return append([]string(nil), s.askProviders...)
}

// AskProvider returns the provider /api/ask is using now.
func (s *Server) AskProvider() string {
	return currentProvider(&s.askProvider, s.cfg.AskProvider)
}

// SetAskProvider switches /api/ask to provider (see pickProvider).
func (s *Server) SetAskProvider(provider string) bool {
	return pickProvider(&s.askProvider, s.askProviders, provider)
}

// The Ask routes send every round's screenshots, so these caps keep one card
// inside the Ask models' per-request image/payload limits. The client also
// refuses to capture beyond maxAskImages per Ask card.
const (
	maxAskImages      = 10
	maxAskImageBase64 = 8 << 20
)

// handleAsk streams the answer to a spoken question about text the reader
// picked during the recording. It is deliberately not /api/explain: there is
// no vocabulary target and no Merriam-Webster work, only the question, the
// picked phrases and the surrounding passages. It also has its own provider
// selection, so an answer can run on a different model from an explanation.
//
// The SSE contract is /api/explain's: `chunk` events carry answer fragments,
// an optional `error` event carries a user-readable message, and `done` is
// always the last event. Every Ask that reaches the model starts with a
// `search` event ({active:false,enabled:true}); both providers then send
// {active:true/false,enabled:true} around a server-side search or fetch
// (Claude's server_tool_use blocks, OpenRouter's Responses API server-tool
// items). With BRAVE_SEARCH_API_KEY set, `images` events report the image tools
// (searching, found, empty, error, ready; see ask_images.go). HTTP status stays
// 200 after the stream opens.
func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Resolve the tray choice once, so a switch mid-request cannot pair this
	// request's log line with another provider's answer.
	provider := s.AskProvider()
	streamer := s.askLLMs[provider]
	model := s.cfg.AskModelFor(provider)
	sw := &statusWriter{ResponseWriter: w}
	w = sw
	outcome := "ok"
	errMsg := ""
	items := 0
	contexts := 0
	history := 0
	screenshots := 0
	defer func() {
		log.Printf("ask[%s]: model=%s status=%d outcome=%s items=%d contexts=%d history=%d screenshots=%d duration=%s%s",
			cmp.Or(provider, "none"), cmp.Or(model, "-"), sw.Status(), outcome, items, contexts, history, screenshots,
			time.Since(start).Round(time.Millisecond), logError(errMsg))
	}()

	if !requireType(w, r, "application/json", isJSON) {
		outcome = "bad_content_type"
		return
	}
	var body struct {
		Question    string            `json:"question"`
		Items       []prompt.Item     `json:"items"`
		Contexts    []prompt.Context  `json:"contexts"`
		History     []prompt.AskRound `json:"history"`
		Screenshots []string          `json:"screenshots"`
		Timeline    []struct {
			Kind       string `json:"kind"`
			Phrase     string `json:"phrase"`
			Screenshot string `json:"screenshot"`
		} `json:"timeline"`
	}
	if failed := decodeJSON(w, r, &body); failed != "" {
		outcome = failed
		return
	}
	items = len(body.Items)
	contexts = len(body.Contexts)
	history = len(body.History)
	screenshots = len(body.Screenshots)

	send := startSSE(sw)
	defer send("done", map[string]any{})

	ctx := r.Context()
	if streamer == nil {
		outcome = "no_provider"
		errMsg = "Neither ASK_CLAUDE_API_KEY nor ASK_OPENROUTER_API_KEY is set."
		send("error", map[string]any{"message": errMsg})
		return
	}
	if strings.TrimSpace(body.Question) == "" {
		outcome = "no_question"
		errMsg = "No spoken question."
		send("error", map[string]any{"message": errMsg})
		return
	}

	if len(body.Screenshots) > maxAskImages {
		outcome = "too_many_screenshots"
		errMsg = "This Ask card can carry at most 10 screenshots."
		send("error", map[string]any{"message": errMsg})
		return
	}
	images, err := s.shots.getMany(body.Screenshots)
	if err != nil {
		outcome = "missing_screenshot"
		errMsg = "A screenshot is no longer available. Take it again."
		send("error", map[string]any{"message": errMsg})
		return
	}
	encodedBytes := 0
	for _, img := range images {
		encodedBytes += len(img.Data)
	}
	if encodedBytes > maxAskImageBase64 {
		outcome = "screenshots_too_large"
		errMsg = "The screenshots are too large for this Ask model. Take fewer or smaller ones."
		send("error", map[string]any{"message": errMsg})
		return
	}
	timeline := make([]prompt.TimelineEntry, 0, len(body.Timeline))
	shotNumber := make(map[string]int, len(body.Screenshots))
	for i, id := range body.Screenshots {
		shotNumber[id] = i + 1
	}
	for _, entry := range body.Timeline {
		switch entry.Kind {
		case "screenshot":
			if n, ok := shotNumber[entry.Screenshot]; ok {
				timeline = append(timeline, prompt.TimelineEntry{Kind: "screenshot", Screenshot: n})
			}
		case "text":
			if phrase := strings.TrimSpace(entry.Phrase); phrase != "" {
				timeline = append(timeline, prompt.TimelineEntry{Kind: "text", Phrase: phrase})
			}
		}
	}
	p := prompt.BuildAsk(body.Question, body.Items, body.Contexts, body.History, len(images), timeline, start)
	// The image tools are client tools: the main model decides whether to call
	// them, and the backend executes Brave when it does. They are available on
	// both Ask choices because they are not the provider's web search. Without
	// a Brave key the tools are simply not offered.
	var tools []llm.ToolDef
	var toolExec llm.ToolExecutor
	if s.images != nil {
		tools = askImageTools()
		toolExec = s.askImageExecutor(len(body.History), send)
	}
	// Every Ask choice has the provider's web tools (Claude's, or OpenRouter's
	// server tools). They run before the model writes the answer. Tell the card
	// they are there, and then when one starts and ends, so its indicator can say
	// "Searching the web…" instead of guessing from a pause in the answer.
	send("search", map[string]any{"active": false, "enabled": true})
	onText := func(t string) {
		send("chunk", map[string]any{"text": t})
	}
	onSearch := func(active bool) {
		send("search", map[string]any{"active": active, "enabled": true})
	}
	result := streamer.StreamWithTools(ctx, p, images, tools, toolExec, onText, onSearch)
	if !result.OK {
		if ctx.Err() != nil {
			outcome = "client_gone"
			return
		}
		outcome = "error"
		errMsg = result.UserMessage()
		send("error", map[string]any{"message": errMsg})
	}
}
