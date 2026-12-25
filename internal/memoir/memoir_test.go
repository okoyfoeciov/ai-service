package memoir

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"
)

// Prompt baseline, built with tag "K4FZZZX". The check pair pins the current
// check.txt (see the package comment for how it differs from the owner's
// language-check rule).
const (
	checkLen      = 21323
	checkSHA      = "71968bd3ebd08434b8e3bc6478969f979de45d091c86292b003729306ce5c7e2"
	parityTag     = "K4FZZZX"
	parityCheckIn = "Yesterday I go to office at morning.\n\nRain. Coffee."
)

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// TestPromptParity pins the prompt byte for byte against the baseline above.
// Lengths are in runes; the SHA-256 is over bytes.
func TestPromptParity(t *testing.T) {
	got := buildWithTag(parityCheckIn, parityTag)
	if utf8.RuneCountInString(got) != checkLen || sha(got) != checkSHA {
		t.Fatalf("check prompt drift: runes=%d sha=%s (want %d %s)",
			utf8.RuneCountInString(got), sha(got), checkLen, checkSHA)
	}
}

// TestTagShape: every request gets a seven-character K-prefixed marker that
// does not occur in the content. Collision avoidance is best-effort here; the
// loop in newTag is what guarantees it.
func TestTagShape(t *testing.T) {
	for i := 0; i < 50; i++ {
		content := "entry K4FZZZX entry"
		tag := newTag(content)
		if strings.Contains(content, tag) {
			t.Fatalf("tag %q collides with content", tag)
		}
		if len(tag) != 7 || tag[0] != 'K' {
			t.Fatalf("tag %q has wrong shape", tag)
		}
	}
}

func TestParseCheck(t *testing.T) {
	raw := "{\"corrected\":\"A B.\",\"issues\":[{\"category\":\"tense\",\"original\":\"go\",\"suggestion\":\"went\",\"reason\":\"past tense\"}]}"
	out := TryParseCheckResult(raw)
	if out == nil || out.Corrected != "A B." || len(out.Issues) != 1 {
		t.Fatalf("direct parse failed: %+v", out)
	}
	// Fenced.
	out = TryParseCheckResult("```json\n" + raw + "\n```")
	if out == nil || out.Corrected != "A B." {
		t.Fatalf("fenced parse failed")
	}
	// Fenced, with a fence inside the entry too.
	inner := strings.Replace(raw, "A B.", "I ran ```go test``` twice.", 1)
	out = TryParseCheckResult("```json\n" + inner + "\n```")
	if out == nil || out.Corrected != "I ran ```go test``` twice." || len(out.Issues) != 1 {
		t.Fatalf("a fence inside the entry lost the check: %+v", out)
	}
	// Fenced with another tag, and a brace after the fence.
	out = TryParseCheckResult("```JSON\n" + raw + "\n```\nnote {x}")
	if out == nil || out.Corrected != "A B." {
		t.Fatalf("a brace after the fence lost the check")
	}
	// Prose around the object.
	out = TryParseCheckResult("here:\n" + raw + "\nthanks")
	if out == nil || out.Corrected != "A B." {
		t.Fatalf("salvage parse failed")
	}
	// No corrected key: unusable, never served as a correction.
	if TryParseCheckResult("{\"variants\":[]}") != nil {
		t.Fatalf("check-shaped gate accepted an unrelated reply")
	}
	if TryParseCheckResult("{\"corrected\":null,\"issues\":[]}") != nil {
		t.Fatalf("a null correction accepted")
	}
	if TryParseCheckResult("not json at all") != nil {
		t.Fatalf("garbage accepted")
	}
}

// TestNormalizeCategory: the category is lower-cased and joined with "_", an
// empty one is "grammar", and a reason that starts "British:" or "regional:"
// (or "British English:", "regional American:"), after any white space, quote
// or markdown, always yields not_general_american, so a British form never
// reaches a client as a plain error. So does a category the model named
// another way ("British English"). The colon is required, and a reason that
// starts with a real error keeps that error's category even when it goes on
// to name a British form.
func TestNormalizeCategory(t *testing.T) {
	for _, c := range []struct{ category, reason, want string }{
		{"tense", "past tense needed here", "tense"},
		{"Word Choice", "natives say 'heavy rain'", "word_choice"},
		{"", "past tense needed here", "grammar"},
		{"not_general_american", "British: American spelling is 'color'", CategoryNotGeneralAmerican},
		{"Not General American", "regional: general American says 'in line'", CategoryNotGeneralAmerican},
		{"not-general-american", "", CategoryNotGeneralAmerican},
		{"spelling", "British: American spelling is 'color'", CategoryNotGeneralAmerican},
		{"preposition", " regional: general American says 'in line'", CategoryNotGeneralAmerican},
		{"spelling", "'recieve' is misspelled", "spelling"},
		// A real error and a British form in one span: the real error leads.
		{"tense", "past tense needed; British: American spelling is 'realize'", "tense"},
		// Leading white space, a byte order mark, quotes and markdown.
		{"spelling", "**British:** American spelling is 'color'", CategoryNotGeneralAmerican},
		{"spelling", "\"British: American spelling is 'color'\"", CategoryNotGeneralAmerican},
		{"spelling", "\uFEFFBritish: American spelling is 'color'", CategoryNotGeneralAmerican},
		{"spelling", "\u00A0British: American spelling is 'color'", CategoryNotGeneralAmerican},
		{"spelling", "“British: American spelling is 'color'”", CategoryNotGeneralAmerican},
		{"spelling", "‘British: American spelling is 'color'’", CategoryNotGeneralAmerican},
		{"spelling", "'British: American spelling is 'color''", CategoryNotGeneralAmerican},
		{"preposition", "_regional:_ general American says 'in line'", CategoryNotGeneralAmerican},
		{"preposition", "`regional:` general American says 'in line'", CategoryNotGeneralAmerican},
		{"preposition", " \t* regional: general American says 'in line'", CategoryNotGeneralAmerican},
		// The longer prefixes, in any case.
		{"spelling", "British English: American spelling is 'color'", CategoryNotGeneralAmerican},
		{"spelling", "BRITISH ENGLISH: American spelling is 'color'", CategoryNotGeneralAmerican},
		{"word_choice", "regional American: general American says 'you all'", CategoryNotGeneralAmerican},
		{"word_choice", "Regional american: general American says 'you all'", CategoryNotGeneralAmerican},
		// Other names for the category.
		{"british", "", CategoryNotGeneralAmerican},
		{"British English", "American spelling is 'color'", CategoryNotGeneralAmerican},
		{"Regional", "", CategoryNotGeneralAmerican},
		{"regional-american", "", CategoryNotGeneralAmerican},
		{"Regional English", "", CategoryNotGeneralAmerican},
		{"non_general_american", "", CategoryNotGeneralAmerican},
		{"Not General American English", "", CategoryNotGeneralAmerican},
		// Not a prefix, not an alias: the category stays.
		{"spelling", "British needs a capital", "spelling"},
		{"spelling", "British English needs a capital", "spelling"},
		{"word_choice", "regional American usage, 'you all' in print", "word_choice"},
		{"word_choice", "Britishism: natives say 'truck'", "word_choice"},
		{"spelling", "UK: American spelling is 'color'", "spelling"},
		{"spelling", "> British: American spelling is 'color'", "spelling"},
		{"american_english", "", "american_english"},
		{"uk", "", "uk"},
		{"British spelling", "", "british_spelling"},
		{"", "", "grammar"},
		{"  ", "\uFEFF", "grammar"},
	} {
		if got := NormalizeCategory(c.category, c.reason); got != c.want {
			t.Errorf("NormalizeCategory(%q, %q) = %q, want %q", c.category, c.reason, got, c.want)
		}
	}
}

func TestSanityFloor(t *testing.T) {
	if SanityFloor("<same as input>", "a long entry here") {
		t.Fatalf("placeholder accepted")
	}
	if SanityFloor("short", strings.Repeat("x", 100)) {
		t.Fatalf("truncated correction accepted")
	}
	if !SanityFloor("a fine correction of similar length", "a fine entry of similar size!!") {
		t.Fatalf("good correction refused")
	}
}

// TestCheckPromptFollowsLanguageRule: check.txt follows the owner's language
// check rule (~/.claude/CLAUDE.md): every mistake, phrasing natives do not
// use included, and no cap on the count. Since 2026-12-10 it also says, next
// to that instruction, that a wording in use is never a mistake; since
// 2026-12-12 the measure of "in use" is what good writers publish (edited
// American prose), not what native speakers say, and a habit of casual speech
// is a mistake. A British or regional American form is reported under its own
// category, not_general_american, because it is not wrong English; an issue
// that holds both such a form and a real error starts its reason with the real
// error, so NormalizeCategory keeps it an error.
func TestCheckPromptFollowsLanguageRule(t *testing.T) {
	for _, want := range []string{"still flag it", "however many there are", "Your standard is edited American prose", "A wording good writers do use is never a mistake", "Judge any other habit of speech by the same test", "doubt about whether a phrase is natural means no issue", "exactly one of these ten words", "with category not_general_american and never with another category", "the reason starts with the real error, never with \"British:\" or \"regional:\""} {
		if !strings.Contains(checkTmpl, want) {
			t.Errorf("check prompt lacks %q", want)
		}
	}
	for _, bad := range []string{"at most", "Minimal means", "do not pad", "Note-style shorthand", "unfamiliar capitalised"} {
		if strings.Contains(checkTmpl, bad) {
			t.Errorf("check prompt still holds back: %q", bad)
		}
	}
}

// TestConversationPrompt: with earlier turns the conversation block sits just
// before the entry, the turns are labelled, and nothing else of check.txt
// moves. Without turns the prompt is the plain check, byte for byte.
func TestConversationPrompt(t *testing.T) {
	turns := []Turn{
		{Question: "What does charge mean here?", Answer: "It means to accuse formally."},
		{Question: "And the second one?", Answer: "To ask a price."},
	}
	got := buildConversationWithTag(parityCheckIn, turns, parityTag, "KCONVTG")
	plain := buildWithTag(parityCheckIn, parityTag)
	at := strings.Index(got, "CONVERSATION\nFor this check")
	if at < 0 {
		t.Fatal("conversation block missing")
	}
	end := strings.Index(got, "<<<END_CONVERSATION_KCONVTG>>>\n\n")
	if end < 0 {
		t.Fatal("conversation fence missing")
	}
	block := got[at : end+len("<<<END_CONVERSATION_KCONVTG>>>\n\n")]
	if strings.Replace(got, block, "", 1) != plain {
		t.Fatal("the conversation block changed check.txt outside itself")
	}
	if !strings.HasPrefix(got[at+len(block):], entryHeader) {
		t.Fatal("conversation block is not right before the entry header")
	}
	if strings.Count(got, parityTag) != strings.Count(plain, parityTag) {
		t.Fatal("the entry's tag must mark only the entry")
	}
	want := "<<<CONVERSATION_KCONVTG>>>\nAUTHOR:\nWhat does charge mean here?\n\nASSISTANT:\nIt means to accuse formally.\n\n" +
		"AUTHOR:\nAnd the second one?\n\nASSISTANT:\nTo ask a price.\n<<<END_CONVERSATION_KCONVTG>>>"
	if !strings.Contains(block, want) {
		t.Fatalf("turns rendered wrong:\n%s", block)
	}
	if BuildCheckPromptInConversation(parityCheckIn, nil) == "" ||
		strings.Contains(BuildCheckPromptInConversation(parityCheckIn, nil), "CONVERSATION") {
		t.Fatal("no turns must give the plain prompt")
	}
}

// TestConversationPlaceholdersInert: a turn or entry that spells a template
// placeholder is copied through, never expanded.
func TestConversationPlaceholdersInert(t *testing.T) {
	turns := []Turn{{Question: "what is __CONTENT__?", Answer: "and __TAG__ and __CTAG__ and __CONVERSATION__"}}
	got := buildConversationWithTag("my __CONVERSATION__ entry", turns, parityTag, "KCONVTG")
	for _, s := range []string{"what is __CONTENT__?", "and __TAG__ and __CTAG__ and __CONVERSATION__", "my __CONVERSATION__ entry"} {
		if !strings.Contains(got, s) {
			t.Fatalf("%q was expanded", s)
		}
	}
	if strings.Count(got, "my __CONVERSATION__ entry") != 1 {
		t.Fatal("entry appears more than once")
	}
}

// TestConversationTagAvoidsTurns: the fence tag never occurs in the turns.
func TestConversationTagAvoidsTurns(t *testing.T) {
	turns := []Turn{{Question: "q", Answer: "a"}}
	conv := renderConversation(turns)
	for i := 0; i < 50; i++ {
		tag := newTag("entry\n" + conv)
		if strings.Contains(conv, tag) {
			t.Fatal("tag collides")
		}
	}
}

func TestFitConversation(t *testing.T) {
	ten := strings.Repeat("x", 10)
	turns := []Turn{
		{Question: ten, Answer: ten}, // 20
		{Question: " ", Answer: ""},  // blank: skipped
		{Question: ten, Answer: ten}, // 20
		{Question: ten, Answer: ten}, // 20
	}
	kept, dropped := FitConversation(turns, 2*(20+turnLabels)+5)
	if len(kept) != 2 || dropped != 1 {
		t.Fatalf("kept %d dropped %d, want 2 and 1", len(kept), dropped)
	}
	kept, dropped = FitConversation(turns, 3*(20+turnLabels))
	if len(kept) != 3 || dropped != 0 {
		t.Fatalf("kept %d dropped %d, want 3 and 0", len(kept), dropped)
	}
	// The newest turn alone is too long: its answer is cut, the question kept.
	long := []Turn{{Question: "old", Answer: "old"}, {Question: "q?", Answer: strings.Repeat("é", 100)}}
	kept, dropped = FitConversation(long, 30+turnLabels)
	if len(kept) != 1 || dropped != 1 || kept[0].Question != "q?" ||
		!strings.HasSuffix(kept[0].Answer, truncateMark) ||
		UTF16Len(renderConversation(kept)) > 30+turnLabels || !utf8.ValidString(kept[0].Answer) {
		t.Fatalf("cut wrong: %+v dropped %d", kept, dropped)
	}
	// A question longer than the budget drops everything.
	kept, dropped = FitConversation([]Turn{{Question: strings.Repeat("q", 50), Answer: "a"}}, 30)
	if len(kept) != 0 || dropped != 1 {
		t.Fatalf("kept %d dropped %d, want 0 and 1", len(kept), dropped)
	}
	// The cap bounds the rendered conversation, labels included.
	many := make([]Turn, 500)
	for i := range many {
		many[i] = Turn{Question: "q", Answer: "a"}
	}
	kept, _ = FitConversation(many, 1000)
	if UTF16Len(renderConversation(kept)) > 1000 {
		t.Fatalf("rendered %d > 1000", UTF16Len(renderConversation(kept)))
	}
}

func TestUTF16Len(t *testing.T) {
	for s, want := range map[string]int{
		"":         0,
		"abc":      3,
		"’":        1, // 3 UTF-8 bytes, one UTF-16 unit
		"é":        1,
		"😀":        2, // outside the BMP: a surrogate pair in JS
		"a’😀":      4,
		"\xff\xfe": 2, // invalid UTF-8: one U+FFFD per byte
	} {
		if got := UTF16Len(s); got != want {
			t.Errorf("UTF16Len(%q) = %d, want %d", s, got, want)
		}
	}
}
