package server

import "strings"

// AssemblyAI's live API: one persistent request while the recording is made.
// The model is Universal-3.6 Pro; the X-AAI-Model header selects it. The Sync
// API has no server-side default. AssemblyAI retired universal-3-5-pro on Sync
// and routes it to 3.6, but the response does not say which model served it,
// so the header names 3.6 directly instead of relying on that routing.
// /v1/transcribe/live takes raw PCM, so transcribe_stream.go pipes the
// MediaRecorder stream through ffmpeg first.
var assemblyAILiveURL = "https://sync.assemblyai.com/v1/transcribe/live"

const assemblyAIModel = "universal-3-6-pro"

type assemblyAIResponse struct {
	Text  string `json:"text"`
	Words []struct {
		Text  string `json:"text"`
		Start *int   `json:"start"` // milliseconds from the first sample; absent when unaligned
		End   *int   `json:"end"`
	} `json:"words"`
}

// firstWordMS is the start of the first word the service could align, and
// whether there was one. comart trims the recording's lead-in here; a word
// without a start is skipped, and a response with no timings at all says
// nothing rather than guessing.
func (r assemblyAIResponse) firstWordMS() (int, bool) {
	for _, w := range r.Words {
		if w.Start != nil && *w.Start >= 0 {
			return *w.Start, true
		}
	}
	return 0, false
}

// lastWordMS is the END of the last word the service could align. comart ends
// the microphone clip here: the recognizer knows which sound was the last word,
// including a soft final "s" or "th" that an energy threshold would miss. A word
// without an end is skipped; no timings at all says nothing rather than guessing.
func (r assemblyAIResponse) lastWordMS() (int, bool) {
	for i := len(r.Words) - 1; i >= 0; i-- {
		if r.Words[i].End != nil && *r.Words[i].End >= 0 {
			return *r.Words[i].End, true
		}
	}
	return 0, false
}

// streamWord is one entry of /api/transcribe/stream's "words" list, which a
// caller gets only by asking with exactly ?words=1 (added 2026-12-13 for
// comart's listening card, which loops one word or a phrase of the clip it
// plays and needs to know where each word sits). start_ms and end_ms are in
// first_word_ms's time base: milliseconds from the first sample of the
// recording as ffmpeg decoded it. Both providers fill it the same way
// (Deepgram's words: appendDeepgramWords). A word the provider could not align
// keeps its text and carries neither field, so the client can still line this
// list up with the words it shows by their text, and that word simply has no
// timing. A word never carries one of the two without the other.
type streamWord struct {
	Text    string `json:"text"`
	StartMS *int   `json:"start_ms,omitempty"`
	EndMS   *int   `json:"end_ms,omitempty"`
}

// wordTimings is the words AssemblyAI returned, in its order, at most limit of
// them, as the client-facing streamWord list. The order is the transcript's and
// is never re-sorted by time (unlike the verbatim route's wordList): an
// unaligned word has no time to sort by, and the client's alignment walks both
// lists front to back. A word with no text after trimming says nothing and is
// left out. A word keeps its timing only when both ends are there, the start is
// not negative and the end is not before the start; anything else is the
// text-only case above rather than a guess. The result is never nil, so an
// answer with no words says "words":[] and not null.
func (r assemblyAIResponse) wordTimings(limit int) []streamWord {
	words := make([]streamWord, 0, min(len(r.Words), limit))
	for _, w := range r.Words {
		if len(words) >= limit {
			break
		}
		text := strings.TrimSpace(w.Text)
		if text == "" {
			continue
		}
		word := streamWord{Text: text}
		if w.Start != nil && w.End != nil && *w.Start >= 0 && *w.End >= *w.Start {
			start, end := *w.Start, *w.End
			word.StartMS, word.EndMS = &start, &end
		}
		words = append(words, word)
	}
	return words
}
