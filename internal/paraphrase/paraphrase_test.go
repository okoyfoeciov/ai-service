package paraphrase

import (
	"regexp"
	"strings"
	"testing"
)

// The text sits once between two markers of one per-request tag, and a
// placeholder spelled inside it stays as the speaker said it.
func TestBuildPrompt(t *testing.T) {
	content := "I say __TAG__ and __CONTENT__.\n\nIs it okay?"
	got := BuildPrompt(content)
	m := regexp.MustCompile(`(?s)<<<TEXT_(K[0-9A-Z]{6})>>>\n(.*)\n<<<END_TEXT_(K[0-9A-Z]{6})>>>`).FindStringSubmatch(got)
	if m == nil || m[1] != m[3] || m[2] != content {
		t.Fatalf("fenced text %q", m)
	}
	if strings.Count(got, m[1]) != 3 || strings.Count(got, "__TAG__") != 1 || strings.Count(got, "__CONTENT__") != 1 {
		t.Error("a placeholder was left in the template, or one in the text was filled")
	}
}
