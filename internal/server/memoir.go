package server

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"ai-service/internal/llm"
	"ai-service/internal/memoir"
)

// The Memoir handler, for Cairn's Memoir tab and comart's mic card: proofread an
// entry (check). The limits and response shapes are the clients' contract;
// keep them stable. Unparsed model text is never handed back as a correction.
//
// Unlike /api/explain this is non-streaming: the client renders the finished
// result, so the handler collects the stream and responds once. The clients
// are Server.memoirLLMs, separate from /api/explain's; the tray picker chooses
// which one answers, and there is no per-request model choice.

// MemoirProviders returns the configured Memoir providers, in the order the
// tray menu shows them. The slice is a copy.
func (s *Server) MemoirProviders() []string {
	return append([]string(nil), s.memoirProviders...)
}

// MemoirProvider returns the provider /api/memoir/check is using now.
func (s *Server) MemoirProvider() string {
	return currentProvider(&s.memoirProvider, s.cfg.MemoirProvider)
}

// SetMemoirProvider switches /api/memoir/check to provider (see pickProvider).
func (s *Server) SetMemoirProvider(provider string) bool {
	return pickProvider(&s.memoirProvider, s.memoirProviders, provider)
}

// memoirComplete runs one prompt to completion, collecting streamed fragments.
func memoirComplete(r *http.Request, streamer llm.Streamer, prompt string) (string, llm.Result) {
	var sb strings.Builder
	res := streamer.Stream(r.Context(), prompt, func(t string) { sb.WriteString(t) })
	return sb.String(), res
}

// handleMemoirCheck — POST /api/memoir/check {"content": "...", "context": [...]}.
//
// `context` is optional: the conversation `content` is the latest message of,
// oldest turn first, as [{"question", "answer"}] (comart's Ask card sends its
// earlier rounds). It is only read, never checked; FitConversation keeps the
// newest turns within memoir.ConversationMaxChars. Without it the prompt is
// the plain journal-entry check every other client gets.
func (s *Server) handleMemoirCheck(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Resolve the tray choice once, so a switch mid-request cannot pair this
	// request's log line with another provider's model.
	provider := s.MemoirProvider()
	streamer := s.memoirLLMs[provider]
	model := s.cfg.MemoirModelFor(provider)
	sw := &statusWriter{ResponseWriter: w}
	w = sw
	outcome := "ok"
	issueCount := 0
	contextTurns, contextDropped := 0, 0
	defer func() {
		ctx := ""
		if contextTurns > 0 || contextDropped > 0 {
			ctx = fmt.Sprintf(" context=%d", contextTurns)
			if contextDropped > 0 {
				ctx += fmt.Sprintf(" context_dropped=%d", contextDropped)
			}
		}
		log.Printf("memoir[%s]: model=%s status=%d outcome=%s issues=%d%s duration=%s",
			cmp.Or(provider, "none"), cmp.Or(model, "-"), sw.Status(), outcome, issueCount, ctx, time.Since(start).Round(time.Millisecond))
	}()

	if !requireType(w, r, "application/json", isJSON) {
		outcome = "bad_request"
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	var body struct {
		Content string        `json:"content"`
		Context []memoir.Turn `json:"context"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		outcome = "bad_request"
		jsonError(w, "Invalid JSON.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		outcome = "empty"
		writeJSON(w, http.StatusOK, map[string]any{"corrected": "", "issues": []memoir.CheckIssue{}, "raw": ""})
		return
	}
	if memoir.UTF16Len(body.Content) > memoir.CheckMaxChars {
		outcome = "too_long"
		jsonError(w, fmt.Sprintf("entry too long (max %d chars)", memoir.CheckMaxChars), http.StatusBadRequest)
		return
	}
	if streamer == nil {
		outcome = "no_key"
		jsonError(w, "Neither MEMOIR_CLAUDE_API_KEY nor MEMOIR_OPENROUTER_API_KEY is set.", http.StatusServiceUnavailable)
		return
	}

	turns, dropped := memoir.FitConversation(body.Context, memoir.ConversationMaxChars)
	contextTurns, contextDropped = len(turns), dropped
	rawText, res := memoirComplete(r, streamer, memoir.BuildCheckPromptInConversation(body.Content, turns))
	if !res.OK {
		if r.Context().Err() != nil {
			outcome = "client_gone"
			return
		}
		outcome = "upstream_error"
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": res.UserMessage(), "raw": rawText})
		return
	}
	parsed := memoir.TryParseCheckResult(rawText)
	if parsed == nil {
		outcome = "unparsed"
		// Never send unparsed model text back as `corrected`: clients read
		// `corrected` as the fixed entry (Cairn shows it above the warning).
		// Send the author's own text instead; the raw reply stays under `raw`.
		writeJSON(w, http.StatusOK, map[string]any{
			"corrected": body.Content, "issues": []memoir.CheckIssue{},
			"raw": rawText, "warning": "LLM did not return JSON",
		})
		return
	}
	issues := make([]memoir.CheckIssue, 0, len(parsed.Issues))
	for _, it := range parsed.Issues {
		if it.Original == "" || it.Suggestion == "" {
			continue
		}
		it.Category = memoir.NormalizeCategory(it.Category, it.Reason)
		issues = append(issues, it)
		if len(issues) >= memoir.CheckMaxIssues {
			break
		}
	}
	issueCount = len(issues)
	corrected := parsed.Corrected
	var warning any
	if !memoir.SanityFloor(corrected, body.Content) {
		outcome = "implausible"
		corrected = body.Content
		warning = "model returned an implausible correction; showing your original text"
	}
	resp := map[string]any{"corrected": corrected, "issues": issues, "raw": rawText}
	if warning != nil {
		resp["warning"] = warning
	}
	writeJSON(w, http.StatusOK, resp)
}
