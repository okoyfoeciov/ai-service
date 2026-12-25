package server

import (
	"cmp"
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"ai-service/internal/llm"
	"ai-service/internal/mw"
	"ai-service/internal/prompt"
)

// ExplainProviders returns the configured explain providers, in the order the
// tray menu shows them. The slice is a copy.
func (s *Server) ExplainProviders() []string {
	return append([]string(nil), s.explainProviders...)
}

// ExplainProvider returns the provider /api/explain is using now.
func (s *Server) ExplainProvider() string {
	return currentProvider(&s.explainProvider, s.cfg.ExplainProvider)
}

// SetExplainProvider switches /api/explain to provider (see pickProvider).
func (s *Server) SetExplainProvider(provider string) bool {
	return pickProvider(&s.explainProvider, s.explainProviders, provider)
}

// handleExplain streams a plain-English explanation of the chosen words as SSE.
// Errors after the stream opens ride as an in-stream `error` event (HTTP status
// stays 200); `done` is always last.
func (s *Server) handleExplain(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Resolve the tray choice once, so a switch mid-request cannot pair this
	// request's log line with another provider's answer.
	provider := s.ExplainProvider()
	streamer := s.explainLLMs[provider]
	model := s.cfg.ExplainModelFor(provider)
	sw := &statusWriter{ResponseWriter: w}
	w = sw
	outcome := "ok"
	errMsg := ""
	items := 0
	prons := 0
	defer func() {
		log.Printf("explain[%s]: model=%s status=%d outcome=%s items=%d prons=%d duration=%s%s",
			cmp.Or(provider, "none"), cmp.Or(model, "-"), sw.Status(), outcome, items, prons,
			time.Since(start).Round(time.Millisecond), logError(errMsg))
	}()

	if !requireType(w, r, "application/json", isJSON) {
		outcome = "bad_content_type"
		return
	}
	var body struct {
		Text    string        `json:"text"`
		Items   []prompt.Item `json:"items"`
		History []string      `json:"history"`
	}
	if failed := decodeJSON(w, r, &body); failed != "" {
		outcome = failed
		return
	}
	items = len(body.Items)

	send := startSSE(sw)
	defer send("done", map[string]any{})

	ctx := r.Context()

	if streamer == nil {
		outcome = "no_provider"
		errMsg = "Neither OPENROUTER_API_KEY nor CLAUDE_API_KEY is set."
		send("error", map[string]any{"message": errMsg})
		return
	}
	if len(body.Items) == 0 {
		outcome = "no_items"
		errMsg = "No words selected."
		send("error", map[string]any{"message": errMsg})
		return
	}

	// Pre-fetch Merriam-Webster pronunciation variants for single words.
	var wordsToFetch []string
	seen := map[string]bool{}
	for _, it := range body.Items {
		if len(it.Words) != 1 {
			continue
		}
		wl := strings.ToLower(it.Words[0])
		if seen[wl] {
			continue
		}
		seen[wl] = true
		wordsToFetch = append(wordsToFetch, wl)
	}

	pronBundle := map[string]mw.Bundle{}
	if len(wordsToFetch) > 0 {
		var ok bool
		if pronBundle, ok = s.prefetchPron(ctx, wordsToFetch); !ok {
			outcome = "client_gone"
			return // client gone; the deferred done event is all that is left
		}
		prons = len(pronBundle)
		if len(pronBundle) > 0 {
			send("pron-data", map[string]any{"prons": pronBundle})
		}
	}

	// The prompt's static rules come first and are the same on every request, so
	// a client that marks them for caching (llm.PartsStreamer: OpenRouter's) lets
	// the provider reuse them. Claude gets the same text as one string.
	parts := prompt.BuildParts(body.Text, body.Items, body.History, pronBundle)
	onChunk := func(t string) {
		send("chunk", map[string]any{"text": t})
	}
	var result llm.Result
	if ps, ok := streamer.(llm.PartsStreamer); ok {
		result = ps.StreamParts(ctx, parts.Static, parts.Dynamic, onChunk)
	} else {
		result = streamer.Stream(ctx, parts.String(), onChunk)
	}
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

// Bounds on the Merriam-Webster prefetch. A burst of parallel lookups invites
// Cloudflare's challenge, and one black-holed lookup can run for over a minute
// (a 20 s client timeout, several attempts, a cross-reference to follow), so
// the explanation waits for MW only so long before going on without it.
const (
	mwConcurrency = 4
	mwBudget      = 10 * time.Second
)

// prefetchPron looks up MW pronunciation variants for words. Cached words are
// answered at once; the rest go to MW at most mwConcurrency at a time, and the
// bundles that arrived within mwBudget are returned. ok is false when ctx ended
// first. Lookups still running when it returns finish in the background —
// their results still land in mw's cache — but none is used for this request,
// and no new one starts.
func (s *Server) prefetchPron(ctx context.Context, words []string) (bundles map[string]mw.Bundle, ok bool) {
	var (
		mu      sync.Mutex
		results = map[string]mw.Bundle{}
		allDone = make(chan struct{})
		quit    = make(chan struct{})
	)
	defer close(quit)

	go func() {
		// Cache hits first, so a word MW already answered never waits for a
		// slot behind slow network lookups.
		var misses []string
		for _, word := range words {
			select {
			case <-quit:
				return
			default:
			}
			if b, hit := s.mw.CachedBundle(word); hit {
				if b != nil {
					mu.Lock()
					results[word] = *b
					mu.Unlock()
				}
				continue
			}
			misses = append(misses, word)
		}
		var wg sync.WaitGroup
		sem := make(chan struct{}, mwConcurrency)
		for _, word := range misses {
			select {
			case sem <- struct{}{}:
			case <-quit:
				return
			}
			select {
			case <-quit:
				return // the slot won a tie with quit; do not start another lookup
			default:
			}
			wg.Add(1)
			go func(word string) {
				defer func() {
					<-sem
					wg.Done()
				}()
				b, err := s.mw.BundleVariants(word)
				if err != nil {
					log.Printf("mw[%s] threw: %v", word, err)
					return
				}
				if b != nil {
					mu.Lock()
					results[word] = *b
					mu.Unlock()
				}
			}(word)
		}
		wg.Wait()
		close(allDone)
	}()

	timer := time.NewTimer(mwBudget)
	defer timer.Stop()
	select {
	case <-allDone:
	case <-timer.C:
		log.Printf("mw: prefetch budget (%s) spent; explaining without the rest", mwBudget)
	case <-ctx.Done():
		return nil, false
	}

	mu.Lock()
	defer mu.Unlock()
	bundles = make(map[string]mw.Bundle, len(results))
	for word, b := range results {
		bundles[word] = b
	}
	return bundles, true
}
