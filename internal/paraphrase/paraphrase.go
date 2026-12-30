// Package paraphrase holds the LLM contract for /api/paraphrase: comart's
// transcript card asks for what was said again, in literary General American
// English.
//
// prompt.txt is the owner's rules of 2026-12-30: general American English in a
// literary style (poems, novels, films, plays), but "understandable for a
// normal American, no matter race, education, circumstances, regions". The
// second rule wins when they pull apart. A phrase from an American classic is
// welcome when everyone knows it, in moderation ("Stick to safe phrases. I
// don't want to be called a weirdo"): one at most, and usually none.
//
// The answer is the text itself, not JSON: there is one value, and the card
// shows it as it is. This package never touches the network.
package paraphrase

import (
	_ "embed"
	"strings"

	"ai-service/internal/memoir"
)

//go:embed prompt.txt
var promptTmpl string

// MaxChars caps the text, in UTF-16 code units (what JavaScript's
// String.length counts). It is the writing check's cap: both read the same
// transcript.
const MaxChars = memoir.CheckMaxChars

// BuildPrompt renders the prompt for content. One Replacer pass fills both
// placeholders, so a placeholder spelled in the text is never expanded.
func BuildPrompt(content string) string {
	return strings.NewReplacer(
		"__TAG__", memoir.NewTag(content),
		"__CONTENT__", content,
	).Replace(promptTmpl)
}
