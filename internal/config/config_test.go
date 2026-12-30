package config

import (
	"strings"
	"testing"
)

// clearTranscribeEnv blanks every variable that decides the /api/transcribe/stream
// route, so the machine's own environment cannot leak into a case. It then
// leaves ASSEMBLYAI_API_KEY set, because Load needs at least one transcribe
// provider; the transcribe cases override it. The retired GROQ_API_KEY,
// GROQ_MODEL, PARAKEET_URL, MAI_TRANSCRIBE_API_KEY, AZURE_SPEECH_KEY and
// AZURE_SPEECH_ENDPOINT are cleared too; cases set them to prove Load refuses.
func clearTranscribeEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GROQ_API_KEY", "GROQ_MODEL",
		"ASSEMBLYAI_API_KEY", "DEEPGRAM_API_KEY",
		"PARAKEET_URL", "MAI_TRANSCRIBE_API_KEY", "AZURE_SPEECH_KEY", "AZURE_SPEECH_ENDPOINT",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("ASSEMBLYAI_API_KEY", "test-assemblyai")
}

// clearExplainEnv blanks every variable that decides the explain route, so the
// machine's own environment cannot leak into a case.
func clearExplainEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OPENROUTER_API_KEY", "CLAUDE_API_KEY",
		"EXPLAIN_EFFORT", "EXPLAIN_REASONING_TOKENS",
	} {
		t.Setenv(k, "")
	}
}

// clearAskEnv blanks every variable that decides the ask route, so the
// machine's own environment cannot leak into a case.
func clearAskEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ASK_CLAUDE_API_KEY", "ASK_OPENROUTER_API_KEY",
		"BRAVE_SEARCH_API_KEY", "ASK_EFFORT", "ASK_REASONING_EFFORT",
	} {
		t.Setenv(k, "")
	}
}

// clearMemoirEnv does the same for the variables that decide the Memoir route,
// and the paraphrase's, which falls back to Memoir's keys.
func clearMemoirEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"MEMOIR_CLAUDE_API_KEY", "MEMOIR_OPENROUTER_API_KEY", "MEMOIR_MODEL", "MEMOIR_EFFORT", "MEMOIR_REASONING_EFFORT",
		"PARAPHRASE_CLAUDE_API_KEY", "PARAPHRASE_OPENROUTER_API_KEY"} {
		t.Setenv(k, "")
	}
}

func TestLoadExplainProvider(t *testing.T) {
	cases := []struct {
		name               string
		env                map[string]string
		wantProviders      []string
		wantProvider       string
		wantModel          string
		wantMissingExplain bool
	}{
		{"neither key", nil, nil, "", "", true},
		// OPENROUTER_API_KEY adds one explain choice: GPT-6.2 Sol (keeping the
		// old "openrouter" id).
		{"openrouter", map[string]string{"OPENROUTER_API_KEY": "or"}, []string{ProviderOpenRouter}, ProviderOpenRouter, "openai/gpt-6.2-sol", false},
		{"claude", map[string]string{"CLAUDE_API_KEY": "cl"}, []string{ProviderClaude}, ProviderClaude, "claude-opus-5-6", false},
		{"both", map[string]string{"OPENROUTER_API_KEY": "or", "CLAUDE_API_KEY": "cl"}, []string{ProviderClaude, ProviderOpenRouter}, ProviderClaude, "claude-opus-5-6", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearMemoirEnv(t)
			clearAskEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, missing, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(c.ExplainProviders) != len(tc.wantProviders) {
				t.Fatalf("providers %v, want %v", c.ExplainProviders, tc.wantProviders)
			}
			for i := range tc.wantProviders {
				if c.ExplainProviders[i] != tc.wantProviders[i] {
					t.Fatalf("providers %v, want %v", c.ExplainProviders, tc.wantProviders)
				}
			}
			if c.ExplainProvider != tc.wantProvider || c.ExplainModelFor(c.ExplainProvider) != tc.wantModel {
				t.Errorf("got provider=%q model=%q; want %q %q",
					c.ExplainProvider, c.ExplainModelFor(c.ExplainProvider),
					tc.wantProvider, tc.wantModel)
			}
			gotMissing := false
			for _, m := range missing {
				if strings.HasPrefix(m, "OPENROUTER_API_KEY") {
					gotMissing = true
				}
			}
			if gotMissing != tc.wantMissingExplain {
				t.Errorf("missing %v, want explain missing=%v", missing, tc.wantMissingExplain)
			}
		})
	}
}

func TestExplainRouteNamesTheProviderAndModel(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearMemoirEnv(t)
	clearAskEnv(t)
	t.Setenv("CLAUDE_API_KEY", "cl")
	c, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ExplainRoute(); !strings.Contains(got, "Claude") || !strings.Contains(got, "claude-opus-5-6") || !strings.Contains(got, "medium") {
		t.Errorf("route %q", got)
	}

	t.Setenv("OPENROUTER_API_KEY", "or")
	c, _, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	got := c.ExplainRoute()
	for _, want := range []string{"Claude", "openai/gpt-6.2-sol", "OpenAI fast tier",
		"2 providers", "tray picker", "starting on Claude Platform"} {
		if !strings.Contains(got, want) {
			t.Errorf("route %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "gemini") {
		t.Errorf("route %q still names Gemini", got)
	}
	// Kimi K3.1 Pro is retired: its id has no model, and a tray choice saved
	// for it moves to GPT-6.2 Sol.
	if got := c.ExplainModelFor("openrouter-kimi"); got != "" {
		t.Errorf("retired kimi id still has model %q", got)
	}
	if got := RetiredExplainProviders["openrouter-kimi"]; got != ProviderOpenRouter {
		t.Errorf("retired kimi id maps to %q", got)
	}

	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("CLAUDE_API_KEY", "")
	c, _, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ExplainRoute(); !strings.Contains(got, "OPENROUTER_API_KEY") || !strings.Contains(got, "CLAUDE_API_KEY") {
		t.Errorf("unconfigured route %q does not name both keys", got)
	}
}

// Thinking depth is fixed in code, like the models. Leftover tuning variables
// from older installs must be ignored rather than change a route or stop the
// service.
func TestThinkingControlsAreFixed(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearAskEnv(t)
	clearMemoirEnv(t)
	for k, v := range map[string]string{
		"EXPLAIN_REASONING_TOKENS":  "999999",
		"EXPLAIN_EFFORT":            "turbo",
		"ASK_EFFORT":                "low",
		"ASK_REASONING_EFFORT":      "none",
		"MEMOIR_EFFORT":             "max",
		"MEMOIR_REASONING_EFFORT":   "low",
		"OPENROUTER_API_KEY":        "or",
		"CLAUDE_API_KEY":            "cl",
		"ASK_CLAUDE_API_KEY":        "cl",
		"ASK_OPENROUTER_API_KEY":    "or",
		"MEMOIR_CLAUDE_API_KEY":     "cl",
		"MEMOIR_OPENROUTER_API_KEY": "or",
	} {
		t.Setenv(k, v)
	}
	c, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ExplainRoute(); !strings.Contains(got, "effort medium") ||
		!strings.Contains(got, "openai/gpt-6.2-sol, reasoning low") || strings.Contains(got, "kimi") {
		t.Errorf("explain route %q does not use the fixed thinking controls", got)
	}
	if got := c.AskRoute(); !strings.Contains(got, "effort medium") ||
		!strings.Contains(got, "openai/gpt-6.2-sol, reasoning medium") || !strings.Contains(got, "web search + fetch on") {
		t.Errorf("ask route %q does not use the fixed thinking controls", got)
	}
	if got := c.MemoirRoute(); !strings.Contains(got, "effort medium") || !strings.Contains(got, "openai/gpt-6.1-terra, reasoning low") {
		t.Errorf("memoir route %q does not use the fixed thinking controls", got)
	}
}

func TestLoadAskProvider(t *testing.T) {
	cases := []struct {
		name           string
		env            map[string]string
		wantProviders  []string
		wantProvider   string
		wantModel      string
		wantMissingAsk bool
	}{
		{"no key", nil, nil, "", "", true},
		{"claude", map[string]string{"ASK_CLAUDE_API_KEY": "cl"}, []string{ProviderClaude}, ProviderClaude, "claude-opus-5-6", false},
		{"openrouter", map[string]string{"ASK_OPENROUTER_API_KEY": "or"}, []string{ProviderOpenRouter}, ProviderOpenRouter, "openai/gpt-6.2-sol", false},
		{"both", map[string]string{"ASK_CLAUDE_API_KEY": "cl", "ASK_OPENROUTER_API_KEY": "or"}, []string{ProviderClaude, ProviderOpenRouter}, ProviderClaude, "claude-opus-5-6", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearAskEnv(t)
			clearMemoirEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, missing, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(c.AskProviders) != len(tc.wantProviders) {
				t.Fatalf("providers %v, want %v", c.AskProviders, tc.wantProviders)
			}
			for i := range tc.wantProviders {
				if c.AskProviders[i] != tc.wantProviders[i] {
					t.Fatalf("providers %v, want %v", c.AskProviders, tc.wantProviders)
				}
			}
			if c.AskProvider != tc.wantProvider || c.AskModelFor(c.AskProvider) != tc.wantModel {
				t.Errorf("got provider=%q model=%q; want %q %q",
					c.AskProvider, c.AskModelFor(c.AskProvider),
					tc.wantProvider, tc.wantModel)
			}
			gotMissing := false
			for _, m := range missing {
				if strings.HasPrefix(m, "ASK_CLAUDE_API_KEY") {
					gotMissing = true
				}
			}
			if gotMissing != tc.wantMissingAsk {
				t.Errorf("missing %v, want ask missing=%v", missing, tc.wantMissingAsk)
			}
		})
	}
}

func TestAskKeysAreIndependentOfExplainKeys(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearAskEnv(t)
	clearMemoirEnv(t)
	t.Setenv("CLAUDE_API_KEY", "explain-claude")
	c, _, err := Load()
	if err != nil || c.ExplainProvider != ProviderClaude || c.AskProvider != "" {
		t.Fatalf("explain %q ask %q err %v", c.ExplainProvider, c.AskProvider, err)
	}
	t.Setenv("ASK_CLAUDE_API_KEY", "ask-claude")
	c, _, err = Load()
	if err != nil || c.AskProvider != ProviderClaude || len(c.AskProviders) != 1 {
		t.Fatalf("ask %q providers %v err %v", c.AskProvider, c.AskProviders, err)
	}
	// The explain OpenRouter key must not select OpenRouter for Ask.
	t.Setenv("OPENROUTER_API_KEY", "explain-openrouter")
	c, _, err = Load()
	if err != nil || c.AskProvider != ProviderClaude || len(c.AskProviders) != 1 {
		t.Fatalf("ask %q providers %v err %v after setting only the explain OpenRouter key",
			c.AskProvider, c.AskProviders, err)
	}
	t.Setenv("ASK_OPENROUTER_API_KEY", "ask-openrouter")
	c, _, err = Load()
	if err != nil || len(c.AskProviders) != 2 || c.AskProviders[1] != ProviderOpenRouter {
		t.Fatalf("ask %q providers %v err %v after adding the ask OpenRouter key",
			c.AskProvider, c.AskProviders, err)
	}
}

func TestAskRouteNamesTheProviderAndModel(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearAskEnv(t)
	clearMemoirEnv(t)
	t.Setenv("ASK_CLAUDE_API_KEY", "cl")
	c, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.AskRoute(); !strings.Contains(got, "Claude") || !strings.Contains(got, "claude-opus-5-6") ||
		!strings.Contains(got, "medium") || !strings.Contains(got, "web search + fetch on") {
		t.Errorf("route %q", got)
	}

	t.Setenv("ASK_OPENROUTER_API_KEY", "or")
	c, _, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	got := c.AskRoute()
	for _, want := range []string{"Claude", "OpenRouter", "openai/gpt-6.2-sol", "reasoning medium", "2 choices", "tray picker", "starting on Claude Platform", "web search + fetch on"} {
		if !strings.Contains(got, want) {
			t.Errorf("route %q missing %q", got, want)
		}
	}

	if got := (Config{}).AskRoute(); !strings.Contains(got, "ASK_CLAUDE_API_KEY") ||
		!strings.Contains(got, "ASK_OPENROUTER_API_KEY") {
		t.Errorf("unconfigured route %q does not name both keys", got)
	}
}

func TestLoadMemoirProvider(t *testing.T) {
	cases := []struct {
		name                      string
		env                       map[string]string
		wantProviders             []string
		wantProvider, wantModel   string
		wantMissingMemoir, wantOK bool
	}{
		{"no key", nil, nil, "", "", true, true},
		{"claude defaults", map[string]string{"MEMOIR_CLAUDE_API_KEY": "cl"}, []string{ProviderClaude}, ProviderClaude, "claude-opus-5-6", false, true},
		{"claude custom", map[string]string{"MEMOIR_CLAUDE_API_KEY": "cl", "MEMOIR_MODEL": "claude-sonnet-5-5"}, []string{ProviderClaude}, ProviderClaude, "claude-sonnet-5-5", false, true},
		{"claude with a non-Claude model id", map[string]string{"MEMOIR_CLAUDE_API_KEY": "cl", "MEMOIR_MODEL": "not-a-claude-model"}, nil, "", "", false, false},
		{"openrouter only", map[string]string{"MEMOIR_OPENROUTER_API_KEY": "or"}, []string{ProviderOpenRouter}, ProviderOpenRouter, "openai/gpt-6.1-terra", false, true},
		{"both start on claude", map[string]string{"MEMOIR_CLAUDE_API_KEY": "cl", "MEMOIR_OPENROUTER_API_KEY": "or"},
			[]string{ProviderClaude, ProviderOpenRouter}, ProviderClaude, "claude-opus-5-6", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearMemoirEnv(t)
			clearAskEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, missing, err := Load()
			if (err == nil) != tc.wantOK {
				t.Fatalf("err %v, want ok=%v", err, tc.wantOK)
			}
			if !tc.wantOK {
				return
			}
			if strings.Join(c.MemoirProviders, ",") != strings.Join(tc.wantProviders, ",") || c.MemoirProvider != tc.wantProvider {
				t.Errorf("providers %v starting %q, want %v starting %q", c.MemoirProviders, c.MemoirProvider, tc.wantProviders, tc.wantProvider)
			}
			if got := c.MemoirModelFor(c.MemoirProvider); got != tc.wantModel {
				t.Errorf("model %q, want %q", got, tc.wantModel)
			}
			gotMissing := false
			for _, m := range missing {
				if strings.Contains(m, "MEMOIR_CLAUDE_API_KEY") && strings.Contains(m, "MEMOIR_OPENROUTER_API_KEY") {
					gotMissing = true
				}
			}
			if gotMissing != tc.wantMissingMemoir {
				t.Errorf("missing %v, want memoir missing=%v", missing, tc.wantMissingMemoir)
			}
		})
	}
}

// The plain OPENROUTER_API_KEY belongs to /api/explain alone, like
// CLAUDE_API_KEY: it must not add a Memoir choice.
func TestMemoirOpenRouterKeyIsSeparateFromExplains(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearMemoirEnv(t)
	clearAskEnv(t)
	t.Setenv("OPENROUTER_API_KEY", "or")
	c, _, err := Load()
	if err != nil || len(c.MemoirProviders) != 0 || c.ExplainProvider != ProviderOpenRouter {
		t.Fatalf("memoir %v explain %q err %v", c.MemoirProviders, c.ExplainProvider, err)
	}
	if got := c.MemoirModelFor(ProviderOpenRouter); got != "openai/gpt-6.1-terra" {
		t.Errorf("OpenRouter Memoir model %q", got)
	}
}

// The plain CLAUDE_API_KEY belongs to /api/explain alone: it must not select
// Claude for Memoir, and an empty MEMOIR_ line counts as unset.
func TestMemoirKeysAreIndependentOfExplainKeys(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearMemoirEnv(t)
	clearAskEnv(t)
	t.Setenv("CLAUDE_API_KEY", "cl")
	c, _, err := Load()
	if err != nil || c.MemoirProvider != "" || c.ExplainProvider != ProviderClaude {
		t.Fatalf("memoir %q explain %q err %v", c.MemoirProvider, c.ExplainProvider, err)
	}
	t.Setenv("MEMOIR_CLAUDE_API_KEY", "memoir-claude")
	c, _, err = Load()
	if err != nil || c.MemoirProvider != ProviderClaude {
		t.Fatalf("memoir %q err %v", c.MemoirProvider, err)
	}
}

func TestMemoirRouteNamesTheProviderAndModel(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearMemoirEnv(t)
	clearAskEnv(t)
	t.Setenv("MEMOIR_CLAUDE_API_KEY", "cl")
	c, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.MemoirRoute(); !strings.Contains(got, "Claude") || !strings.Contains(got, "claude-opus-5-6") || !strings.Contains(got, "medium") {
		t.Errorf("route %q", got)
	}
	t.Setenv("MEMOIR_OPENROUTER_API_KEY", "or")
	c, _, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.MemoirRoute(); !strings.Contains(got, "openai/gpt-6.1-terra, reasoning low, OpenAI flex tier") ||
		!strings.Contains(got, "2 choices; tray picker, starting on Claude Platform") {
		t.Errorf("two-choice route %q", got)
	}
	clearMemoirEnv(t)
	c, _, _ = Load()
	if got := c.MemoirRoute(); !strings.Contains(got, "MEMOIR_CLAUDE_API_KEY") || !strings.Contains(got, "MEMOIR_OPENROUTER_API_KEY") {
		t.Errorf("unconfigured route %q does not name both keys", got)
	}
}

func TestLoadRequiresTranscribeProvider(t *testing.T) {
	cases := []struct {
		name          string
		env           map[string]string
		wantProviders []string
		wantOK        bool
	}{
		{"none set", map[string]string{"ASSEMBLYAI_API_KEY": ""}, nil, false},
		{"assemblyai", map[string]string{"ASSEMBLYAI_API_KEY": "aai"}, []string{ProviderAssemblyAI}, true},
		{"deepgram", map[string]string{"ASSEMBLYAI_API_KEY": "", "DEEPGRAM_API_KEY": "dg"}, []string{ProviderDeepgram}, true},
		{"both", map[string]string{"ASSEMBLYAI_API_KEY": "aai", "DEEPGRAM_API_KEY": "dg"}, []string{ProviderAssemblyAI, ProviderDeepgram}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearMemoirEnv(t)
			clearAskEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, _, err := Load()
			if (err == nil) != tc.wantOK {
				t.Fatalf("err %v, want ok=%v", err, tc.wantOK)
			}
			if !tc.wantOK {
				if err == nil || !strings.Contains(err.Error(), "ASSEMBLYAI_API_KEY") ||
					!strings.Contains(err.Error(), "DEEPGRAM_API_KEY") {
					t.Fatalf("err %v, want one naming both keys", err)
				}
				return
			}
			if len(c.TranscribeProviders) != len(tc.wantProviders) {
				t.Fatalf("providers %v, want %v", c.TranscribeProviders, tc.wantProviders)
			}
			for i := range tc.wantProviders {
				if c.TranscribeProviders[i] != tc.wantProviders[i] {
					t.Fatalf("providers %v, want %v", c.TranscribeProviders, tc.wantProviders)
				}
			}
			if c.TranscribeProvider != tc.wantProviders[0] {
				t.Errorf("starting provider %q, want %q", c.TranscribeProvider, tc.wantProviders[0])
			}
		})
	}
}

func TestLoadRefusesRetiredParakeetURL(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearMemoirEnv(t)
	clearAskEnv(t)
	t.Setenv("PARAKEET_URL", "http://127.0.0.1:8790")
	_, _, err := Load()
	if err == nil || !strings.Contains(err.Error(), "PARAKEET_URL") || !strings.Contains(err.Error(), "no longer supported") {
		t.Fatalf("err %v, want one saying PARAKEET_URL is no longer supported", err)
	}
}

func TestLoadRefusesRetiredGroqVariables(t *testing.T) {
	for _, key := range []string{"GROQ_API_KEY", "GROQ_MODEL"} {
		t.Run(key, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearMemoirEnv(t)
			clearAskEnv(t)
			t.Setenv(key, "old-value")
			_, _, err := Load()
			if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "no longer used") {
				t.Fatalf("err %v, want one naming retired %s", err, key)
			}
		})
	}
}

func TestLoadRefusesRetiredAzureVariables(t *testing.T) {
	for _, key := range []string{"MAI_TRANSCRIBE_API_KEY", "AZURE_SPEECH_KEY", "AZURE_SPEECH_ENDPOINT"} {
		t.Run(key, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearMemoirEnv(t)
			clearAskEnv(t)
			t.Setenv(key, "old-value")
			_, _, err := Load()
			if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "no longer used") {
				t.Fatalf("err %v, want one naming retired %s", err, key)
			}
		})
	}
}

func TestTranscribeRouteNamesTheProviderAndModel(t *testing.T) {
	clearTranscribeEnv(t)
	clearExplainEnv(t)
	clearMemoirEnv(t)
	clearAskEnv(t)
	c, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	got := c.TranscribeRoute()
	for _, w := range []string{"AssemblyAI", "universal-3-6-pro"} {
		if !strings.Contains(got, w) {
			t.Errorf("route %q missing %q", got, w)
		}
	}

	t.Setenv("DEEPGRAM_API_KEY", "dg")
	c, _, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	got = c.TranscribeRoute()
	for _, w := range []string{"AssemblyAI", "Deepgram", "nova-3", "2 providers", "tray picker", "starting on AssemblyAI Universal-3.6 Pro"} {
		if !strings.Contains(got, w) {
			t.Errorf("route %q missing %q", got, w)
		}
	}

	if got := (Config{}).TranscribeRoute(); !strings.Contains(got, "ASSEMBLYAI_API_KEY") ||
		!strings.Contains(got, "DEEPGRAM_API_KEY") {
		t.Errorf("unconfigured route %q does not name both keys", got)
	}
}

// The paraphrase takes its own keys, and Memoir's where its own is empty; the
// models are fixed, so MEMOIR_MODEL does not reach it.
func TestLoadParaphraseProvider(t *testing.T) {
	cases := []struct {
		name                       string
		env                        map[string]string
		wantProviders              string
		wantClaude, wantOpenRouter string
		wantMissing                bool
	}{
		{"no key", nil, "", "", "", true},
		{"explain's and ask's keys are not used", map[string]string{"CLAUDE_API_KEY": "e", "ASK_OPENROUTER_API_KEY": "a"}, "", "", "", true},
		{"memoir's keys", map[string]string{"MEMOIR_CLAUDE_API_KEY": "mc", "MEMOIR_OPENROUTER_API_KEY": "mo", "MEMOIR_MODEL": "claude-sonnet-5-5"},
			"claude,openrouter", "mc", "mo", false},
		{"its own keys win", map[string]string{"MEMOIR_CLAUDE_API_KEY": "mc", "PARAPHRASE_CLAUDE_API_KEY": "pc", "PARAPHRASE_OPENROUTER_API_KEY": "po"},
			"claude,openrouter", "pc", "po", false},
		{"one of its own", map[string]string{"PARAPHRASE_OPENROUTER_API_KEY": "po"}, "openrouter", "", "po", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearTranscribeEnv(t)
			clearExplainEnv(t)
			clearAskEnv(t)
			clearMemoirEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, missing, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(c.ParaphraseProviders, ","); got != tc.wantProviders {
				t.Errorf("providers %q, want %q", got, tc.wantProviders)
			}
			if c.ParaphraseClaudeAPIKey != tc.wantClaude || c.ParaphraseOpenRouterAPIKey != tc.wantOpenRouter {
				t.Errorf("keys %q %q, want %q %q", c.ParaphraseClaudeAPIKey, c.ParaphraseOpenRouterAPIKey, tc.wantClaude, tc.wantOpenRouter)
			}
			if got := strings.Contains(strings.Join(missing, "\n"), "PARAPHRASE_CLAUDE_API_KEY"); got != tc.wantMissing {
				t.Errorf("missing %v, want paraphrase missing=%v", missing, tc.wantMissing)
			}
			if tc.wantMissing {
				return
			}
			if c.ParaphraseProvider != c.ParaphraseProviders[0] {
				t.Errorf("starts on %q", c.ParaphraseProvider)
			}
			if c.ParaphraseModelFor(ProviderClaude) != "claude-opus-5-6" || c.ParaphraseModelFor(ProviderOpenRouter) != "openai/gpt-6.2-sol" {
				t.Errorf("models %q %q", c.ParaphraseModelFor(ProviderClaude), c.ParaphraseModelFor(ProviderOpenRouter))
			}
			if route := c.ParaphraseRoute(); !strings.Contains(route, "openai/gpt-6.2-sol, reasoning low, OpenAI fast tier") {
				t.Errorf("route %q", route)
			}
		})
	}
}
