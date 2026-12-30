// Package config loads ai-service's runtime configuration from environment
// variables (see .env.example).
package config

import (
	"cmp"
	"fmt"
	"os"
	"strings"
)

// Providers that can serve /api/transcribe/stream and /api/live (the first two),
// and /api/explain, /api/ask, /api/memoir/check and /api/paraphrase (the others). Each route may have every configured provider enabled at
// once; the tray picker selects the active one.
const (
	ProviderAssemblyAI = "assemblyai"
	ProviderDeepgram   = "deepgram"

	ProviderOpenRouter = "openrouter"
	ProviderClaude     = "claude"
)

// RetiredExplainProviders maps the id of an explain choice that no longer
// exists to the choice that replaces it, so a tray selection saved for the old
// one moves there instead of falling back to the first provider. Kimi K3.1 Pro
// was /api/explain's second OpenRouter choice until 2026-11-18, when a blind
// accuracy benchmark found serious errors in 29 of its 183 answers against
// none for GPT-6.2 Sol.
var RetiredExplainProviders = map[string]string{
	"openrouter-kimi": ProviderOpenRouter,
}

type Config struct {
	ListenAddr string // where the Go server binds (loopback; nothing fronts it — loopback is the trust boundary)

	// Mic transcription (/api/transcribe/stream: comart's microphone)
	// runs on AssemblyAI's Universal-3.6 Pro or Deepgram Nova-3, both live
	// APIs. At least one key is required: Load refuses to start without a
	// provider.
	AssemblyAIKey  string
	DeepgramAPIKey string
	// TranscribeProviders lists every configured provider in a fixed order. It
	// has at least one entry after Load succeeds; the tray picker appears when
	// there is more than one.
	TranscribeProviders []string
	// TranscribeProvider is the provider /api/transcribe/stream starts on: the first
	// entry of TranscribeProviders, unless main restores a selection saved by
	// the tray picker.
	TranscribeProvider string

	// Word explanations (/api/explain) run on Claude Platform or OpenRouter.
	// OPENROUTER_API_KEY enables GPT-6.2 Sol.
	// Both may be configured at once; the tray picker then chooses which one
	// answers. At least one key is needed for the feature, but a missing key
	// only makes the handler report it at request time.
	OpenRouterAPIKey string
	ClaudeAPIKey     string
	// ExplainProviders lists every configured explain provider in a fixed
	// order (Claude, OpenRouter GPT-6.2 Sol). It is
	// empty when no key is set.
	ExplainProviders []string
	// ExplainProvider is the provider /api/explain starts on: the first entry
	// of ExplainProviders, unless main restores a selection saved by the tray
	// picker.
	ExplainProvider string

	// Ask (/api/ask) runs on Claude Platform or OpenRouter. Both may be
	// configured at once; the tray picker then chooses which one answers.
	// The Claude and OpenRouter keys are deliberately separate from the explain
	// and Memoir keys, so each route can keep its own credential.
	AskClaudeAPIKey     string
	AskOpenRouterAPIKey string
	// BraveSearchAPIKey enables the native image-search tools on every Ask
	// choice. It is optional: without it, /api/ask answers exactly as before
	// and simply offers no image tools.
	BraveSearchAPIKey string
	// AskProviders lists every configured ask provider in a fixed order
	// (Claude, OpenRouter). It is empty when no key is set.
	AskProviders []string
	// AskProvider is the provider /api/ask starts on: the first entry of
	// AskProviders, unless main restores a selection saved by the tray picker.
	AskProvider string

	// Memoir (/api/memoir/check) runs on Claude Platform or OpenRouter (GPT-6.1
	// Terra). Both may be configured at once; the tray picker then chooses
	// which one answers. Every Memoir variable starts with MEMOIR_, because the
	// plain CLAUDE_API_KEY and OPENROUTER_API_KEY already belong to
	// /api/explain.
	MemoirClaudeAPIKey     string
	MemoirOpenRouterAPIKey string
	// MemoirProviders lists every configured Memoir provider in a fixed order
	// (Claude, OpenRouter). It is empty when no key is set; the handler then
	// reports the missing key.
	MemoirProviders []string
	// MemoirProvider is the provider /api/memoir/check starts on: the first
	// entry of MemoirProviders, unless main restores a selection saved by the
	// tray picker.
	MemoirProvider string

	// Paraphrase (/api/paraphrase, comart's transcript card) runs on Claude
	// Platform or OpenRouter (GPT-6.2 Sol). Both may be configured at once; the
	// tray picker then chooses which one answers. Each key left empty is the
	// Memoir route's (resolveParaphrase): the two buttons sit side by side on
	// one card and read the same text.
	ParaphraseClaudeAPIKey     string
	ParaphraseOpenRouterAPIKey string
	// ParaphraseProviders lists every configured paraphrase provider in a fixed
	// order (Claude, OpenRouter). It is empty when no key is set.
	ParaphraseProviders []string
	// ParaphraseProvider is the provider /api/paraphrase starts on: the first
	// entry of ParaphraseProviders, unless main restores a selection saved by
	// the tray picker.
	ParaphraseProvider string

	// LiveProviders lists the recognizers /api/live can use, in a fixed order
	// (Deepgram, AssemblyAI), from the same two keys as /api/transcribe/stream.
	// LiveProvider is the one it starts on, unless main restores a selection
	// saved by the tray picker.
	LiveProviders []string
	LiveProvider  string
	// MemoirModel is the Claude model id for Memoir's Claude choice
	// (claude-opus-5-6). When MEMOIR_MODEL is unset it defaults to that. The
	// OpenRouter choice's model is fixed.
	MemoirModel string
}

// Defaults for the fixed models, and the fixed thinking controls shared by the
// routes. Models and thinking depth are deliberately not environment settings
// (but for MEMOIR_MODEL, the model of Memoir's Claude choice): every start and
// every tray switch must answer with the same model and the same reasoning
// depth.
const (
	defaultOpenRouterExplainModel    = "openai/gpt-6.2-sol"
	defaultOpenRouterAskModel        = "openai/gpt-6.2-sol"
	defaultOpenRouterMemoirModel     = "openai/gpt-6.1-terra"
	defaultOpenRouterParaphraseModel = "openai/gpt-6.2-sol"
	defaultClaudeModel               = "claude-opus-5-6"

	// ClaudeEffort is Claude's output_config.effort (low, medium, high, xhigh
	// or max), the only thinking control a Claude model takes. Current models
	// reject a separate thinking-token budget, while max_tokens still caps the
	// answer.
	ClaudeEffort = "medium"
	// OpenRouterExplainReasoningEffort is GPT-6.2 Sol's thinking level on
	// /api/explain (reasoning.effort). Sol cannot turn thinking off; at low,
	// GPT-6.1 Sol thought a few dozen tokens per answer (measured 2026-11-15).
	// Thinking is never shown.
	OpenRouterExplainReasoningEffort = "low"
	// OpenRouterMemoirReasoningEffort is GPT-6.1 Terra's thinking level on
	// /api/memoir/check. In the 2026-11-16 proofreading benchmark low caught as
	// many mistakes as medium, at less cost and time.
	OpenRouterMemoirReasoningEffort = "low"
	// OpenRouterParaphraseReasoningEffort is GPT-6.2 Sol's thinking level on
	// /api/paraphrase: explain's, because the reader waits for a few sentences.
	OpenRouterParaphraseReasoningEffort = "low"
	// OpenRouterAskReasoningEffort is the Ask model's thinking level
	// (reasoning.effort) on GPT-6.2 Sol. It is one step above explain's low:
	// an Ask answer reasons over picked passages, earlier rounds and web
	// results. The owner chose medium on 2026-11-18; it was not benchmarked.
	OpenRouterAskReasoningEffort = "medium"
	// OpenRouterAskWebResults is the most results one web search may return.
	// Ten is the most Exa includes in OpenRouter's base per-request price.
	// OpenRouter runs the search on Exa (see newOpenRouterAsk).
	OpenRouterAskWebResults = 10
	// OpenRouterAskWebSearches caps how many searches one Ask request may run.
	// Two leaves room for a multi-hop question while keeping cost and latency
	// bounded even when the model wants to search repeatedly.
	OpenRouterAskWebSearches = 2
	// OpenRouterAskWebFetches caps how many full pages one Ask request may
	// open. Search finds the sources; two fetches let the model read the most
	// relevant ones without letting a confused loop crawl the web.
	OpenRouterAskWebFetches = 2
	// OpenRouterAskWebFetchTokens caps the text one fetch adds to the context.
	// 30k tokens is roughly 120 kB, enough for a long article or a small PDF;
	// it keeps two fetches from crowding out the picked page text and history.
	OpenRouterAskWebFetchTokens = 30000
	// ClaudeAskWebSearches caps Claude's direct web searches in one Ask turn.
	// A pause_turn continuation remains the same turn, so the API counts it
	// against this same budget.
	ClaudeAskWebSearches = 2
	// ClaudeAskWebFetches caps Claude's direct web fetches in one Ask turn.
	// Like searches, a pause_turn continuation remains the same turn.
	ClaudeAskWebFetches = 2
	// ClaudeAskWebFetchTokens caps the fetched text in Claude's context, for
	// the same reason as OpenRouter's cap.
	ClaudeAskWebFetchTokens = 30000
	// BraveAskImageSearches caps how many image searches the model may run in
	// one Ask round. Four leaves room for a multi-hop visual question while
	// keeping Brave requests bounded. The model still decides whether to use
	// them.
	BraveAskImageSearches = 4
)

// Load reads config from the environment. It also returns the missing API
// keys; the caller only warns, because each handler reports its own missing
// piece instead of the whole server failing.
//
// The error is for a configuration that must not run at all: neither
// ASSEMBLYAI_API_KEY nor
// DEEPGRAM_API_KEY set, a retired transcription variable still present
// (PARAKEET_URL, MAI_TRANSCRIBE_API_KEY, AZURE_SPEECH_KEY,
// AZURE_SPEECH_ENDPOINT, GROQ_API_KEY, GROQ_MODEL), or a Memoir Claude key
// with a model id that is not Claude's. The caller exits on it.
func Load() (Config, []string, error) {
	c := Config{
		ListenAddr:     env("LISTEN_ADDR", "127.0.0.1:8770"),
		AssemblyAIKey:  os.Getenv("ASSEMBLYAI_API_KEY"),
		DeepgramAPIKey: os.Getenv("DEEPGRAM_API_KEY"),

		OpenRouterAPIKey: os.Getenv("OPENROUTER_API_KEY"),
		ClaudeAPIKey:     os.Getenv("CLAUDE_API_KEY"),

		AskClaudeAPIKey:     os.Getenv("ASK_CLAUDE_API_KEY"),
		AskOpenRouterAPIKey: os.Getenv("ASK_OPENROUTER_API_KEY"),
		BraveSearchAPIKey:   os.Getenv("BRAVE_SEARCH_API_KEY"),

		MemoirClaudeAPIKey:     os.Getenv("MEMOIR_CLAUDE_API_KEY"),
		MemoirOpenRouterAPIKey: os.Getenv("MEMOIR_OPENROUTER_API_KEY"),
		MemoirModel:            os.Getenv("MEMOIR_MODEL"),

		ParaphraseClaudeAPIKey:     os.Getenv("PARAPHRASE_CLAUDE_API_KEY"),
		ParaphraseOpenRouterAPIKey: os.Getenv("PARAPHRASE_OPENROUTER_API_KEY"),
	}

	// Parakeet was removed. Ignoring a leftover URL silently would leave a
	// setting in the file that does nothing while /api/transcribe/stream uses
	// AssemblyAI or Deepgram.
	if os.Getenv("PARAKEET_URL") != "" {
		return c, nil, fmt.Errorf("PARAKEET_URL is no longer supported (the local Parakeet integration was removed). " +
			"Delete the line from ai-service.env; /api/transcribe/stream uses ASSEMBLYAI_API_KEY or DEEPGRAM_API_KEY")
	}
	// Groq was removed when /api/transcribe/stream moved to AssemblyAI and
	// Deepgram. A leftover key or model would sit in the file doing nothing.
	var retiredGroq []string
	for _, k := range []string{"GROQ_API_KEY", "GROQ_MODEL"} {
		if os.Getenv(k) != "" {
			retiredGroq = append(retiredGroq, k)
		}
	}
	if len(retiredGroq) > 0 {
		verb := "is"
		if len(retiredGroq) > 1 {
			verb = "are"
		}
		return c, nil, fmt.Errorf("%s %s no longer used: /api/transcribe/stream now runs on "+
			"AssemblyAI or Deepgram. Delete the retired line(s) from ai-service.env",
			strings.Join(retiredGroq, ", "), verb)
	}
	// The Azure Speech path, and later MAI-Transcribe-2 on OpenRouter, were
	// removed. These old variables must not stay behind doing nothing;
	// OPENROUTER_TRANSCRIBE_API_KEY, MAI-Transcribe-2's last key, is not
	// refused, only ignored.
	var retired []string
	for _, k := range []string{"MAI_TRANSCRIBE_API_KEY", "AZURE_SPEECH_KEY", "AZURE_SPEECH_ENDPOINT"} {
		if os.Getenv(k) != "" {
			retired = append(retired, k)
		}
	}
	if len(retired) > 0 {
		verb := "is"
		if len(retired) > 1 {
			verb = "are"
		}
		return c, nil, fmt.Errorf("%s %s no longer used: MAI-Transcribe-2 and "+
			"/api/transcribe-verbatim were removed. "+
			"Delete the retired line(s) from ai-service.env",
			strings.Join(retired, ", "), verb)
	}
	if err := c.resolveTranscribe(); err != nil {
		return c, nil, err
	}
	c.resolveExplain()
	c.resolveAsk()
	if err := c.resolveMemoir(); err != nil {
		return c, nil, err
	}
	c.resolveParaphrase()

	var missing []string
	for _, k := range []struct{ name, val string }{
		{"OPENROUTER_API_KEY or CLAUDE_API_KEY", c.ExplainProvider},
		{"ASK_CLAUDE_API_KEY or ASK_OPENROUTER_API_KEY", c.AskProvider},
		{"MEMOIR_CLAUDE_API_KEY or MEMOIR_OPENROUTER_API_KEY", c.MemoirProvider},
		{"PARAPHRASE_CLAUDE_API_KEY or PARAPHRASE_OPENROUTER_API_KEY", c.ParaphraseProvider},
	} {
		if k.val == "" {
			missing = append(missing, k.name)
		}
	}
	return c, missing, nil
}

// resolveTranscribe collects the /api/transcribe/stream and /api/live
// providers. An empty variable counts as unset, because .env.example ships
// empty lines.
func (c *Config) resolveTranscribe() error {
	if c.AssemblyAIKey != "" {
		c.TranscribeProviders = append(c.TranscribeProviders, ProviderAssemblyAI)
	}
	if c.DeepgramAPIKey != "" {
		c.TranscribeProviders = append(c.TranscribeProviders, ProviderDeepgram)
	}
	if len(c.TranscribeProviders) == 0 {
		return fmt.Errorf("neither ASSEMBLYAI_API_KEY nor DEEPGRAM_API_KEY is set, so " +
			"/api/transcribe/stream has no provider. Set at least one in ai-service.env")
	}
	c.TranscribeProvider = c.TranscribeProviders[0]
	if c.DeepgramAPIKey != "" {
		c.LiveProviders = append(c.LiveProviders, ProviderDeepgram)
	}
	if c.AssemblyAIKey != "" {
		c.LiveProviders = append(c.LiveProviders, ProviderAssemblyAI)
	}
	c.LiveProvider = c.LiveProviders[0]
	return nil
}

// resolveExplain collects the /api/explain providers. Any key may be set; the
// tray picker then switches between them. An empty key counts as unset, because
// .env.example ships empty lines. Models are fixed per provider.
//
// OPENROUTER_API_KEY adds one choice. GPT-6.2 Sol keeps the "openrouter" id
// that GPT-6.1 Sol and Gemini 3.8 Flash used before it, so a tray choice saved
// for either old OpenRouter entry moves to GPT-6.2 Sol instead of falling back
// to the first provider. RetiredExplainProviders does the same for a choice
// saved for Kimi K3.1 Pro.
func (c *Config) resolveExplain() {
	if c.ClaudeAPIKey != "" {
		c.ExplainProviders = append(c.ExplainProviders, ProviderClaude)
	}
	if c.OpenRouterAPIKey != "" {
		c.ExplainProviders = append(c.ExplainProviders, ProviderOpenRouter)
	}
	if len(c.ExplainProviders) > 0 {
		c.ExplainProvider = c.ExplainProviders[0]
	}
}

// ExplainModelFor returns the fixed model id for provider.
func (c Config) ExplainModelFor(provider string) string {
	switch provider {
	case ProviderClaude:
		return defaultClaudeModel
	case ProviderOpenRouter:
		return defaultOpenRouterExplainModel
	}
	return ""
}

// resolveAsk collects the /api/ask providers. Every key may be set; the tray
// picker then switches between them. An empty key counts as unset, because
// .env.example ships empty lines. Models are fixed per provider.
func (c *Config) resolveAsk() {
	if c.AskClaudeAPIKey != "" {
		c.AskProviders = append(c.AskProviders, ProviderClaude)
	}
	if c.AskOpenRouterAPIKey != "" {
		c.AskProviders = append(c.AskProviders, ProviderOpenRouter)
	}
	if len(c.AskProviders) > 0 {
		c.AskProvider = c.AskProviders[0]
	}
}

// AskModelFor returns the fixed model id for provider.
func (c Config) AskModelFor(provider string) string {
	switch provider {
	case ProviderClaude:
		return defaultClaudeModel
	case ProviderOpenRouter:
		return defaultOpenRouterAskModel
	}
	return ""
}

// resolveMemoir collects the /api/memoir/check providers and settles the
// Claude model. Both keys may be set; the tray picker then switches between
// them. An empty key counts as unset, because .env.example ships empty lines.
// MEMOIR_MODEL applies to the Claude choice only.
func (c *Config) resolveMemoir() error {
	if c.MemoirClaudeAPIKey != "" {
		if c.MemoirModel == "" {
			c.MemoirModel = defaultClaudeModel
		}
		if !strings.HasPrefix(c.MemoirModel, "claude-") {
			return fmt.Errorf("MEMOIR_CLAUDE_API_KEY is set but MEMOIR_MODEL=%q is not a Claude model id "+
				"(they start with \"claude-\", for example %s). Delete the MEMOIR_MODEL "+
				"line to use the default", c.MemoirModel, defaultClaudeModel)
		}
		c.MemoirProviders = append(c.MemoirProviders, ProviderClaude)
	}
	if c.MemoirOpenRouterAPIKey != "" {
		c.MemoirProviders = append(c.MemoirProviders, ProviderOpenRouter)
	}
	if len(c.MemoirProviders) > 0 {
		c.MemoirProvider = c.MemoirProviders[0]
	}
	return nil
}

// MemoirModelFor returns the model id for provider: MemoirModel for Claude,
// the fixed GPT-6.1 Terra id for OpenRouter.
func (c Config) MemoirModelFor(provider string) string {
	switch provider {
	case ProviderClaude:
		return c.MemoirModel
	case ProviderOpenRouter:
		return defaultOpenRouterMemoirModel
	}
	return ""
}

// resolveParaphrase collects the /api/paraphrase providers. A key of its own
// wins; an empty one falls back to the Memoir route's key for the same
// provider, so the paraphrase works wherever the writing check does. The model
// is fixed per provider: MEMOIR_MODEL does not reach this route.
func (c *Config) resolveParaphrase() {
	c.ParaphraseClaudeAPIKey = cmp.Or(c.ParaphraseClaudeAPIKey, c.MemoirClaudeAPIKey)
	c.ParaphraseOpenRouterAPIKey = cmp.Or(c.ParaphraseOpenRouterAPIKey, c.MemoirOpenRouterAPIKey)
	if c.ParaphraseClaudeAPIKey != "" {
		c.ParaphraseProviders = append(c.ParaphraseProviders, ProviderClaude)
	}
	if c.ParaphraseOpenRouterAPIKey != "" {
		c.ParaphraseProviders = append(c.ParaphraseProviders, ProviderOpenRouter)
	}
	if len(c.ParaphraseProviders) > 0 {
		c.ParaphraseProvider = c.ParaphraseProviders[0]
	}
}

// ParaphraseModelFor returns the fixed model id for provider.
func (c Config) ParaphraseModelFor(provider string) string {
	switch provider {
	case ProviderClaude:
		return defaultClaudeModel
	case ProviderOpenRouter:
		return defaultOpenRouterParaphraseModel
	}
	return ""
}

// TranscribeRoute is one line saying where /api/transcribe/stream goes, for the startup log.
func (c Config) TranscribeRoute() string {
	var parts []string
	for _, p := range c.TranscribeProviders {
		switch p {
		case ProviderAssemblyAI:
			parts = append(parts, "AssemblyAI live, model universal-3-6-pro")
		case ProviderDeepgram:
			parts = append(parts, "Deepgram live, model nova-3")
		}
	}
	switch len(parts) {
	case 0:
		return "none (neither ASSEMBLYAI_API_KEY nor DEEPGRAM_API_KEY is set)"
	case 1:
		return parts[0]
	}
	return strings.Join(parts, " and ") +
		fmt.Sprintf(" (%d providers; tray picker, starting on %s)", len(parts), transcribeProviderName(c.TranscribeProvider))
}

// transcribeProviderName is the short human name used in the startup log.
func transcribeProviderName(provider string) string {
	switch provider {
	case ProviderAssemblyAI:
		return "AssemblyAI Universal-3.6 Pro"
	case ProviderDeepgram:
		return "Deepgram Nova-3"
	}
	return provider
}

// LiveRoute is one line saying where /api/live goes, for the startup log.
func (c Config) LiveRoute() string {
	var parts []string
	for _, p := range c.LiveProviders {
		parts = append(parts, liveProviderName(p))
	}
	switch len(parts) {
	case 0:
		return "none (neither ASSEMBLYAI_API_KEY nor DEEPGRAM_API_KEY is set)"
	case 1:
		return parts[0]
	}
	return strings.Join(parts, " and ") +
		fmt.Sprintf(" (%d providers; tray picker, starting on %s)", len(parts), liveProviderName(c.LiveProvider))
}

// liveProviderName is the short human name used in the startup log.
func liveProviderName(provider string) string {
	switch provider {
	case ProviderAssemblyAI:
		return "AssemblyAI 3.7 Realtime-Agent"
	case ProviderDeepgram:
		return "Deepgram Nova-3"
	}
	return provider
}

// ExplainRoute is one line saying where /api/explain goes, for the startup log.
func (c Config) ExplainRoute() string {
	var parts []string
	for _, p := range c.ExplainProviders {
		switch p {
		case ProviderClaude:
			parts = append(parts, fmt.Sprintf("Claude Platform, model %s, effort %s", c.ExplainModelFor(p), ClaudeEffort))
		case ProviderOpenRouter:
			parts = append(parts, fmt.Sprintf("OpenRouter, model %s, reasoning %s, OpenAI fast tier", c.ExplainModelFor(p), OpenRouterExplainReasoningEffort))
		}
	}
	switch len(parts) {
	case 0:
		return "none (neither OPENROUTER_API_KEY nor CLAUDE_API_KEY is set)"
	case 1:
		return parts[0]
	}
	return strings.Join(parts, " and ") +
		fmt.Sprintf(" (%d providers; tray picker, starting on %s)", len(parts), explainProviderName(c.ExplainProvider))
}

// explainProviderName is the short human name used in the startup log.
func explainProviderName(provider string) string {
	switch provider {
	case ProviderClaude:
		return "Claude Platform"
	case ProviderOpenRouter:
		return "OpenRouter GPT-6.2 Sol"
	}
	return provider
}

// AskRoute is one line saying where /api/ask goes, for the startup log.
func (c Config) AskRoute() string {
	var parts []string
	for _, p := range c.AskProviders {
		switch p {
		case ProviderClaude:
			parts = append(parts, fmt.Sprintf("Claude Platform, model %s, effort %s, web search + fetch on", c.AskModelFor(p), ClaudeEffort))
		case ProviderOpenRouter:
			parts = append(parts, fmt.Sprintf("OpenRouter, model %s, reasoning %s, OpenAI standard tier, web search + fetch on", c.AskModelFor(p), OpenRouterAskReasoningEffort))
		}
	}
	switch len(parts) {
	case 0:
		return "none (neither ASK_CLAUDE_API_KEY nor ASK_OPENROUTER_API_KEY is set)"
	case 1:
		return parts[0]
	}
	return strings.Join(parts, " and ") +
		fmt.Sprintf(" (%d choices; tray picker, starting on %s)", len(parts), askProviderName(c.AskProvider))
}

// askProviderName is the short human name used in the startup log.
func askProviderName(provider string) string {
	switch provider {
	case ProviderClaude:
		return "Claude Platform (search + fetch)"
	case ProviderOpenRouter:
		return "OpenRouter (search + fetch)"
	}
	return provider
}

// MemoirRoute is one line saying where /api/memoir/check goes, for the startup log.
func (c Config) MemoirRoute() string {
	var parts []string
	for _, p := range c.MemoirProviders {
		switch p {
		case ProviderClaude:
			parts = append(parts, fmt.Sprintf("Claude Platform, model %s, effort %s", c.MemoirModelFor(p), ClaudeEffort))
		case ProviderOpenRouter:
			parts = append(parts, fmt.Sprintf("OpenRouter, model %s, reasoning %s, OpenAI flex tier", c.MemoirModelFor(p), OpenRouterMemoirReasoningEffort))
		}
	}
	switch len(parts) {
	case 0:
		return "none (neither MEMOIR_CLAUDE_API_KEY nor MEMOIR_OPENROUTER_API_KEY is set)"
	case 1:
		return parts[0]
	}
	return strings.Join(parts, " and ") +
		fmt.Sprintf(" (%d choices; tray picker, starting on %s)", len(parts), memoirProviderName(c.MemoirProvider))
}

// memoirProviderName is the short human name used in the startup log.
func memoirProviderName(provider string) string {
	switch provider {
	case ProviderClaude:
		return "Claude Platform"
	case ProviderOpenRouter:
		return "OpenRouter GPT-6.1 Terra"
	}
	return provider
}

// ParaphraseRoute is one line saying where /api/paraphrase goes, for the
// startup log.
func (c Config) ParaphraseRoute() string {
	var parts []string
	for _, p := range c.ParaphraseProviders {
		switch p {
		case ProviderClaude:
			parts = append(parts, fmt.Sprintf("Claude Platform, model %s, effort %s", c.ParaphraseModelFor(p), ClaudeEffort))
		case ProviderOpenRouter:
			parts = append(parts, fmt.Sprintf("OpenRouter, model %s, reasoning %s, OpenAI fast tier", c.ParaphraseModelFor(p), OpenRouterParaphraseReasoningEffort))
		}
	}
	switch len(parts) {
	case 0:
		return "none (no PARAPHRASE_ or MEMOIR_ key is set)"
	case 1:
		return parts[0]
	}
	// explain's names: the same two choices.
	return strings.Join(parts, " and ") +
		fmt.Sprintf(" (%d choices; tray picker, starting on %s)", len(parts), explainProviderName(c.ParaphraseProvider))
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
