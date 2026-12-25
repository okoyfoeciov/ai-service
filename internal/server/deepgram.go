package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Deepgram's live speech-to-text WebSocket. Nova-3 is Deepgram's
// highest-performing general-purpose model and supports the same one-recording,
// one-final-text flow as our AssemblyAI path. Unlike AssemblyAI's single
// response, Deepgram sends Results messages at speech boundaries; this handler
// joins the final ones. Each of them also times its words, whatever the query
// asks (appendDeepgramWords); the answer carries them only for ?words=1.
var deepgramLiveURL = "wss://api.deepgram.com/v1/listen"

const (
	deepgramModel = "nova-3"
	// Deepgram bills a specific language (not "multi") as Nova-3 Monolingual,
	// which is cheaper than Nova-3 Multilingual. This app is English-only.
	deepgramLanguage = "en"
)

type deepgramMessage struct {
	Type    string `json:"type"`
	IsFinal bool   `json:"is_final"`
	Channel struct {
		Alternatives []struct {
			Transcript string `json:"transcript"`
		} `json:"alternatives"`
	} `json:"channel"`
}

// deepgramWordsMessage is the words of a Results message, read only for a
// ?words=1 request and only from a message deepgramMessage already took text
// from, so a word Deepgram sends malformed can never cost the transcript.
// Deepgram documents words as always there beside the transcript
// (developers.deepgram.com/reference/speech-to-text/listen-streaming): no
// query parameter turns them on, so the Deepgram request is the same with or
// without ?words=1 and costs nothing more.
type deepgramWordsMessage struct {
	Channel struct {
		Alternatives []struct {
			Words []json.RawMessage `json:"words"`
		} `json:"alternatives"`
	} `json:"channel"`
}

// deepgramWord is one of those words. start and end are seconds from the
// start of the audio stream, not of the message ("start time and end time (in
// seconds) from the beginning of the audio stream", docs/live-streaming-audio),
// and this handler sends ffmpeg's PCM from its first sample with nothing
// before it, so they are in the time base AssemblyAI's milliseconds have.
// punctuated_word is the word as the transcript writes it (smart_format and
// punctuate are on); it is optional, so word stands in when it is empty.
type deepgramWord struct {
	Word           string          `json:"word"`
	PunctuatedWord string          `json:"punctuated_word"`
	Start          json.RawMessage `json:"start"`
	End            json.RawMessage `json:"end"`
}

// deepgramSeconds is a word's start or end, and whether it is a number at all
// (not missing, null or a string).
func deepgramSeconds(raw json.RawMessage) (float64, bool) {
	var f *float64
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return 0, false
	}
	return *f, true
}

// appendDeepgramWords adds the words of one final Results message (data, the
// message as Deepgram sent it) to words, in Deepgram's order, until words
// holds limit of them, as the client-facing streamWord list AssemblyAI's
// wordTimings makes. The text is punctuated_word trimmed, or word trimmed when
// that is empty, kept whole even with a space in it (smart_format may make one
// word of a spoken time, "8:37 PM,": Deepgram's docs suggest it but show no
// such word, so it is assumed, not confirmed); a word with neither is left
// out, as is an entry that is not a word object. A word keeps its timing only when both ends are numbers,
// the start is not negative, the end is not before the start and fits an
// int32 of milliseconds; anything else is text only, not a guess. Seconds
// become milliseconds rounded, not cut: Deepgram's 6.0699997 is 6070. Only
// alternatives[0] is read, as for the text. Never logged.
func appendDeepgramWords(words []streamWord, data []byte, limit int) []streamWord {
	if len(words) >= limit {
		return words
	}
	var msg deepgramWordsMessage
	if json.Unmarshal(data, &msg) != nil || len(msg.Channel.Alternatives) == 0 {
		return words
	}
	for _, raw := range msg.Channel.Alternatives[0].Words {
		if len(words) >= limit {
			break
		}
		var w deepgramWord
		if json.Unmarshal(raw, &w) != nil {
			continue
		}
		text := strings.TrimSpace(w.PunctuatedWord)
		if text == "" {
			text = strings.TrimSpace(w.Word)
		}
		if text == "" {
			continue
		}
		word := streamWord{Text: text}
		start, okStart := deepgramSeconds(w.Start)
		end, okEnd := deepgramSeconds(w.End)
		if okStart && okEnd && start >= 0 && end >= start && end*1000 <= math.MaxInt32 {
			startMS, endMS := int(math.Round(start*1000)), int(math.Round(end*1000))
			word.StartMS, word.EndMS = &startMS, &endMS
		}
		words = append(words, word)
	}
	return words
}

// streamDeepgram pipes the incoming recording through ffmpeg into one Deepgram
// live WebSocket. Raw 16 kHz mono PCM is sent as binary frames; after the last
// frame, CloseStream asks Deepgram to flush and close.
func (s *Server) streamDeepgram(w http.ResponseWriter, r *http.Request, body *cappedReader, metrics *streamMetrics) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	words := wantWords(r)

	q := url.Values{}
	q.Set("model", deepgramModel)
	q.Set("language", deepgramLanguage)
	q.Set("smart_format", "true")
	q.Set("punctuate", "true")
	q.Set("encoding", "linear16")
	q.Set("sample_rate", strconv.Itoa(streamSampleRate))
	q.Set("channels", strconv.Itoa(streamChannels))
	q.Set("interim_results", "false")
	q.Set("endpointing", "300")

	conn, _, err := websocket.Dial(ctx, deepgramLiveURL+"?"+q.Encode(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Token " + s.cfg.DeepgramAPIKey}},
	})
	if err != nil {
		jsonErrorDetail(w, "could not reach Deepgram", http.StatusBadGateway, err.Error())
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	pr, pw := io.Pipe()
	cmd, stderr := pcmDecoder(ctx, body, pw)
	cmdDone := make(chan error, 1)
	go func() {
		err := cmd.Run()
		if err != nil {
			_ = pw.CloseWithError(err)
		} else {
			_ = pw.Close()
		}
		cmdDone <- err
	}()

	sendDone := make(chan error, 1)
	go func() {
		defer pr.Close()
		buf := make([]byte, 8192)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				if werr := conn.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					sendDone <- werr
					cancel()
					return
				}
				metrics.addAudio(n)
			}
			switch err {
			case nil:
				continue
			case io.EOF:
				metrics.markAudioDone()
				if werr := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`)); werr != nil {
					sendDone <- werr
					cancel()
					return
				}
				sendDone <- nil
				return
			default:
				sendDone <- err
				cancel()
				return
			}
		}
	}()

	var parts []string
	// The words of the same final segments as parts, in arrival order: Deepgram
	// never sends a span again once it is final, so they are in time order and
	// none twice. Never nil, so an answer with none says "words":[].
	var timings []streamWord
	if words {
		timings = make([]streamWord, 0)
	}
	complete := false // Metadata came: Deepgram has sent all it had
	var readErr error // never nil after the loop: only an error ends it
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			readErr = err
			break
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg deepgramMessage
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Type == "Metadata" {
			complete = true
		}
		if msg.Type != "Results" || !msg.IsFinal || len(msg.Channel.Alternatives) == 0 {
			continue
		}
		if t := strings.TrimSpace(msg.Channel.Alternatives[0].Transcript); t != "" {
			parts = append(parts, t)
			if words {
				timings = appendDeepgramWords(timings, data, maxStreamWords)
			}
		}
	}

	sendErr := <-sendDone
	cmdErr := <-cmdDone

	if body.tooLarge.Load() {
		jsonError(w, "recording too long", http.StatusRequestEntityTooLarge)
		return
	}
	// The connection first: a failed write kills ffmpeg. When ffmpeg fails by
	// itself, sendErr is its error, handed on by the pipe.
	if sendErr != nil && !errors.Is(sendErr, cmdErr) {
		detail := sendErr.Error()
		if websocket.CloseStatus(readErr) != -1 {
			detail = readErr.Error()
		}
		jsonErrorDetail(w, "could not stream the recording to Deepgram", http.StatusBadGateway, detail)
		return
	}
	if cmdErr != nil {
		err := fmt.Errorf("ffmpeg: %v", cmdErr)
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			err = fmt.Errorf("%v: %s", err, detail)
		}
		jsonErrorDetail(w, "could not stream the recording to Deepgram", http.StatusBadGateway, stderrTail(err))
		return
	}
	text := strings.Join(parts, " ")
	if text == "" {
		jsonErrorDetail(w, "deepgram returned no transcript", http.StatusBadGateway, readErr.Error())
		return
	}
	// A connection that drops after CloseStream may have taken the last words
	// with it: an answer without them would look whole.
	if !complete && websocket.CloseStatus(readErr) != websocket.StatusNormalClosure {
		jsonErrorDetail(w, "deepgram closed before the end of the transcript", http.StatusBadGateway, readErr.Error())
		return
	}
	answer := map[string]any{"text": text}
	// As on AssemblyAI, the words go only into the answer, never the request
	// log line. No first_word_ms or last_word_ms: comart's microphone trim on
	// Deepgram is what it was.
	if words {
		answer["words"] = timings
	}
	writeJSON(w, http.StatusOK, answer)
}
