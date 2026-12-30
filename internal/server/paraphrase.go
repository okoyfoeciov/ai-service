package server

import (
	"cmp"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"ai-service/internal/memoir"
	"ai-service/internal/paraphrase"
)

// The paraphrase handler, for the button beside CHECK on comart's transcript
// card: the transcript said again in literary American English
// (internal/paraphrase has the rules). Like the writing check it does not
// stream: the card shows the finished text.

// ParaphraseProviders returns the configured paraphrase providers, in the
// order the tray menu shows them. The slice is a copy.
func (s *Server) ParaphraseProviders() []string {
	return append([]string(nil), s.paraphraseProviders...)
}

// ParaphraseProvider returns the provider /api/paraphrase is using now.
func (s *Server) ParaphraseProvider() string {
	return currentProvider(&s.paraphraseProvider, s.cfg.ParaphraseProvider)
}

// SetParaphraseProvider switches /api/paraphrase to provider (see pickProvider).
func (s *Server) SetParaphraseProvider(provider string) bool {
	return pickProvider(&s.paraphraseProvider, s.paraphraseProviders, provider)
}

// handleParaphrase — POST /api/paraphrase {"content": "..."} → {"text": "..."}.
func (s *Server) handleParaphrase(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Resolve the tray choice once, so a switch mid-request cannot pair this
	// request's log line with another provider's model.
	provider := s.ParaphraseProvider()
	streamer := s.paraphraseLLMs[provider]
	model := s.cfg.ParaphraseModelFor(provider)
	sw := &statusWriter{ResponseWriter: w}
	w = sw
	outcome := "ok"
	defer func() {
		log.Printf("paraphrase[%s]: model=%s status=%d outcome=%s duration=%s",
			cmp.Or(provider, "none"), cmp.Or(model, "-"), sw.Status(), outcome, time.Since(start).Round(time.Millisecond))
	}()

	if !requireType(w, r, "application/json", isJSON) {
		outcome = "bad_request"
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if bad := decodeJSON(w, r, &body); bad != "" {
		outcome = bad
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		outcome = "empty"
		jsonError(w, "There is no text to paraphrase.", http.StatusBadRequest)
		return
	}
	if memoir.UTF16Len(body.Content) > paraphrase.MaxChars {
		outcome = "too_long"
		jsonError(w, fmt.Sprintf("text too long (max %d chars)", paraphrase.MaxChars), http.StatusBadRequest)
		return
	}
	if streamer == nil {
		outcome = "no_key"
		jsonError(w, "Neither PARAPHRASE_CLAUDE_API_KEY nor PARAPHRASE_OPENROUTER_API_KEY is set, and no MEMOIR_ key to use instead.", http.StatusServiceUnavailable)
		return
	}

	text, res := complete(r, streamer, paraphrase.BuildPrompt(body.Content))
	if !res.OK {
		if r.Context().Err() != nil {
			outcome = "client_gone"
			return
		}
		outcome = "upstream_error"
		jsonError(w, res.UserMessage(), http.StatusBadGateway)
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		outcome = "empty_answer"
		jsonError(w, "The model returned no text. Try again.", http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text})
}
