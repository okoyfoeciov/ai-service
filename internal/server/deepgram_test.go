package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"ai-service/internal/config"
)

// The query ai-service has always sent Deepgram (url.Values.Encode sorts the
// keys). ?words=1 changes nothing in it: the words come in every final
// Results message whatever is asked.
const deepgramQuery = "channels=1&encoding=linear16&endpointing=300&interim_results=false" +
	"&language=en&model=nova-3&punctuate=true&sample_rate=16000&smart_format=true"

// The fake Deepgram's messages, shaped as Deepgram documents a live Results
// message (developers.deepgram.com/docs/live-streaming-audio): the words sit
// beside the transcript in channel.alternatives[0], start and end in seconds
// from the start of the stream, with the float noise real answers have
// (6.0699997), and punctuated_word beside word. The words are ones no log line
// could carry by accident, so the log check below means something.
const (
	dgFirst = `{"type":"Results","channel_index":[0,1],"duration":1.98,"start":0,"is_final":true,"speech_final":true,"from_finalize":false,` +
		`"channel":{"alternatives":[{"transcript":"Quokkas eat marmalade.","confidence":0.99,"words":[` +
		`{"word":"quokkas","start":0.48,"end":0.9599999,"confidence":0.99,"punctuated_word":"Quokkas"},` +
		`{"word":"eat","start":0.9599999,"end":1.12,"confidence":0.98,"punctuated_word":"eat"},` +
		`{"word":"marmalade","start":1.12,"end":1.6800001,"confidence":0.97,"punctuated_word":"marmalade."}]}]},` +
		`"metadata":{"request_id":"r1","model_info":{"name":"general-nova-3","version":"2026-01-01","arch":"nova-3"},"model_uuid":"u1"}}`
	// Not final: neither its text nor its words are the answer's.
	dgInterim = `{"type":"Results","channel_index":[0,1],"duration":1,"start":4.48,"is_final":false,"speech_final":false,` +
		`"channel":{"alternatives":[{"transcript":"Wombat","confidence":0.5,"words":[` +
		`{"word":"wombat","start":4.5,"end":5,"confidence":0.5,"punctuated_word":"Wombat"}]}]}}`
	// A final over silence: no transcript, no words.
	dgSilence = `{"type":"Results","channel_index":[0,1],"duration":2.5,"start":1.98,"is_final":true,"speech_final":true,` +
		`"channel":{"alternatives":[{"transcript":"","confidence":0,"words":[]}]}}`
	dgSpeechStarted = `{"type":"SpeechStarted","channel":[0],"timestamp":5.9}`
	// Flushed by CloseStream. Its second word has a space in it, as if
	// smart_format made one word of "eight thirty seven pm" (assumed, not
	// confirmed: Deepgram's docs suggest it but show no such word; split into
	// "8:37" and "PM," it would be two plain words); the last word has no
	// punctuated_word.
	dgLast = `{"type":"Results","channel_index":[0,1],"duration":1.99,"start":5.99,"is_final":true,"speech_final":true,"from_finalize":false,` +
		`"channel":{"alternatives":[{"transcript":"At 8:37 PM, zyzzyva.","confidence":0.99,"words":[` +
		`{"word":"at","start":6.0699997,"end":6.3499994,"confidence":0.99,"punctuated_word":"At"},` +
		`{"word":"8:37 pm","start":6.3499994,"end":7.2,"confidence":0.9,"punctuated_word":"8:37 PM,"},` +
		`{"word":"zyzzyva","start":7.2,"end":7.9799995,"confidence":0.8}]}]}}`

	// The answer to those before ?words=1 existed on Deepgram: writeJSON
	// marshals a map, so these bytes are exact.
	dgTodayAnswer = `{"text":"Quokkas eat marmalade. At 8:37 PM, zyzzyva."}`
	// ... and with ?words=1: the final segments' words in arrival order,
	// punctuated_word preferred, seconds rounded (not cut) to milliseconds:
	// 0.9599999 s is 960 ms, 6.0699997 s is 6070.
	dgWordsAnswer = `{"text":"Quokkas eat marmalade. At 8:37 PM, zyzzyva.","words":[` +
		`{"text":"Quokkas","start_ms":480,"end_ms":960},` +
		`{"text":"eat","start_ms":960,"end_ms":1120},` +
		`{"text":"marmalade.","start_ms":1120,"end_ms":1680},` +
		`{"text":"At","start_ms":6070,"end_ms":6350},` +
		`{"text":"8:37 PM,","start_ms":6350,"end_ms":7200},` +
		`{"text":"zyzzyva","start_ms":7200,"end_ms":7980}]}`
)

// deepgramFake is what the fake Deepgram saw of the last connection.
type deepgramFake struct {
	mu       sync.Mutex
	auth     string
	rawQuery string
	audio    int
}

func (f *deepgramFake) seen() (auth, rawQuery string, audio int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth, f.rawQuery, f.audio
}

// fakeDeepgram points the live URL at a local WebSocket server that behaves
// as Deepgram does for one take: it reads the PCM frames, sends early once
// the first frame has come and late once CloseStream has, then Metadata, and
// closes. Nothing leaves the machine.
func fakeDeepgram(t *testing.T, early, late []string) (*Server, *deepgramFake) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	f := &deepgramFake{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth, f.rawQuery, f.audio = r.Header.Get("Authorization"), r.URL.RawQuery, 0
		f.mu.Unlock()

		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		send := func(msgs []string) {
			for _, m := range msgs {
				_ = c.Write(ctx, websocket.MessageText, []byte(m))
			}
		}
		earlySent := false
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				f.mu.Lock()
				f.audio += len(data)
				f.mu.Unlock()
				if !earlySent {
					earlySent = true
					send(early)
				}
				continue
			}
			var msg struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &msg) != nil || msg.Type != "CloseStream" {
				continue
			}
			send(late)
			send([]string{`{"type":"Metadata","transaction_key":"deprecated","request_id":"r1","sha256":"x","created":"2026-12-13T00:00:00.000Z","duration":8,"channels":1}`})
			_ = c.Close(websocket.StatusNormalClosure, "")
			return
		}
	}))
	t.Cleanup(upstream.Close)
	oldURL := deepgramLiveURL
	deepgramLiveURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
	t.Cleanup(func() { deepgramLiveURL = oldURL })
	return &Server{
		cfg: config.Config{
			DeepgramAPIKey:     "dg-key",
			TranscribeProvider: config.ProviderDeepgram,
		},
		httpShort: upstream.Client(),
	}, f
}

// postDeepgram sends testWAV to the stream route with query and returns the
// answer's status and body.
func postDeepgram(t *testing.T, s *Server, query string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/transcribe/stream"+query, bytes.NewReader(testWAV()))
	req.Host = "127.0.0.1:8770"
	req.Header.Set("Content-Type", "audio/wav")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// The Deepgram request is the same for every query, ?words=1 included, and
// the answer joins the final segments. Without exactly ?words=1 it is the
// text alone, byte for byte as before the option existed on Deepgram, though
// every final Results carries words; with it, the answer also has "words".
func TestTranscribeStreamDeepgram(t *testing.T) {
	s, f := fakeDeepgram(t, []string{dgFirst, dgInterim, dgSilence, dgSpeechStarted}, []string{dgLast})
	for _, tc := range []struct {
		query, want string
	}{
		{"", dgTodayAnswer},
		{"?timestamps=0", dgTodayAnswer},
		{"?timestamps=false", dgTodayAnswer},
		{"?words=0", dgTodayAnswer},
		{"?words=true", dgTodayAnswer},
		{"?words=%201", dgTodayAnswer},
		{"?words=1%20", dgTodayAnswer},
		{"?words=01", dgTodayAnswer},
		{"?words=", dgTodayAnswer},
		{"?words", dgTodayAnswer},
		{"?Words=1", dgTodayAnswer},
		{"?timestamps=0&words=0", dgTodayAnswer},
		{"?words=1", dgWordsAnswer},
		{"?words=1&timestamps=0", dgWordsAnswer},
		{"?timestamps=false&words=1", dgWordsAnswer},
		{"?other=x&words=1", dgWordsAnswer},
	} {
		t.Run(queryName(tc.query), func(t *testing.T) {
			code, body := postDeepgram(t, s, tc.query)
			if code != http.StatusOK {
				t.Fatalf("status %d: %s", code, body)
			}
			if body != tc.want {
				t.Errorf("answer %s\nwant exactly %s", body, tc.want)
			}
			auth, rawQuery, audio := f.seen()
			if auth != "Token dg-key" {
				t.Errorf("Authorization %q, want %q", auth, "Token dg-key")
			}
			if rawQuery != deepgramQuery {
				t.Errorf("Deepgram query %q\nwant exactly %q", rawQuery, deepgramQuery)
			}
			if audio == 0 {
				t.Error("Deepgram received no PCM audio")
			}
		})
	}
}

// ?words=1 answers in the same shape as on AssemblyAI (a client decodes one
// list for both), never with first_word_ms or last_word_ms (comart's
// microphone trim is as it was), and nothing of the words or the text reaches
// the log.
func TestTranscribeStreamDeepgramWordsShapeAndLog(t *testing.T) {
	logs := &lockedBuffer{}
	prevLog := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	s, _ := fakeDeepgram(t, []string{dgFirst, dgSilence}, []string{dgLast})
	queries := []string{"?words=1", "", "?timestamps=0&words=1"}
	for _, q := range queries {
		code, body := postDeepgram(t, s, q)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", queryName(q), code, body)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("%s: answer is not JSON: %v", queryName(q), err)
		}
		for _, k := range []string{"first_word_ms", "last_word_ms"} {
			if _, ok := out[k]; ok {
				t.Errorf("%s: answer has %s: %s", queryName(q), k, body)
			}
		}
		if q == "" {
			continue
		}
		var words []map[string]json.RawMessage
		if err := json.Unmarshal(out["words"], &words); err != nil || len(words) == 0 {
			t.Fatalf("%s: words %s: %v", queryName(q), out["words"], err)
		}
		for i, w := range words {
			_, hasStart := w["start_ms"]
			_, hasEnd := w["end_ms"]
			wantKeys := 1
			if hasStart {
				wantKeys = 3
			}
			if _, ok := w["text"]; !ok || hasStart != hasEnd || len(w) != wantKeys {
				t.Errorf("%s: words[%d] = %v, want text plus both of start_ms/end_ms or neither", queryName(q), i, w)
			}
		}
	}

	got := logs.String()
	if n := strings.Count(got, "transcribe[deepgram]: type=audio/wav status=200"); n != len(queries) {
		t.Fatalf("captured %d request log lines, want %d; log:\n%s", n, len(queries), got)
	}
	for _, said := range []string{"quokkas", "marmalade", "zyzzyva", "8:37", "start_ms", "end_ms", "words"} {
		if strings.Contains(strings.ToLower(got), said) {
			t.Errorf("log carries %q:\n%s", said, got)
		}
	}
}

// A ?words=1 answer always has the key: [] when the final segments carried no
// words (no key, null or []), as on AssemblyAI. A final with no transcript
// gives no words either, so the words never say more than the text.
func TestTranscribeStreamDeepgramWordsEmpty(t *testing.T) {
	s, _ := fakeDeepgram(t, []string{
		`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"first part"}]}}`,
		`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"  ","words":[{"word":"ghost","start":1,"end":2}]}]}}`,
	}, []string{
		`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"second part.","words":null}]}}`,
		`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"third","words":[]}]}}`,
	})
	for q, want := range map[string]string{
		"?words=1": `{"text":"first part second part. third","words":[]}`,
		"":         `{"text":"first part second part. third"}`,
	} {
		if code, body := postDeepgram(t, s, q); code != http.StatusOK || body != want {
			t.Errorf("%s: %d %s, want 200 %s", queryName(q), code, body, want)
		}
	}
}

// No transcript at all is the same 502 with or without ?words=1: the words
// change no error answer.
func TestTranscribeStreamDeepgramNoTranscript(t *testing.T) {
	s, _ := fakeDeepgram(t, []string{dgSilence}, []string{dgSilence})
	code, plain := postDeepgram(t, s, "")
	if code != http.StatusBadGateway || !strings.Contains(plain, `"error":"deepgram returned no transcript"`) {
		t.Fatalf("no query: %d %s, want 502 deepgram returned no transcript", code, plain)
	}
	if code, body := postDeepgram(t, s, "?words=1"); code != http.StatusBadGateway || body != plain {
		t.Errorf("?words=1: %d %s, want exactly the 502 %s", code, body, plain)
	}
}

// The list stops at maxStreamWords, counting across segments in arrival
// order; the text still has every segment.
func TestTranscribeStreamDeepgramWordsCap(t *testing.T) {
	const n = maxStreamWords + 5
	segment := func(from, to int) string {
		texts := make([]string, 0, to-from)
		parts := make([]string, 0, to-from)
		for i := from; i < to; i++ {
			texts = append(texts, fmt.Sprintf("w%d", i))
			parts = append(parts, fmt.Sprintf(`{"word":"w%d","start":%g,"end":%g,"confidence":0.9,"punctuated_word":"w%d"}`,
				i, 1+0.1*float64(i), 1.08+0.1*float64(i), i))
		}
		return fmt.Sprintf(`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":%q,"words":[%s]}]}}`,
			strings.Join(texts, " "), strings.Join(parts, ","))
	}
	s, _ := fakeDeepgram(t, []string{segment(0, 900), segment(900, 1800)}, []string{segment(1800, n)})

	code, body := postDeepgram(t, s, "?words=1")
	if code != http.StatusOK {
		t.Fatalf("status %d: %.300s", code, body)
	}
	var out struct {
		Text  string       `json:"text"`
		Words []streamWord `json:"words"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("answer is not JSON: %v", err)
	}
	if len(out.Words) != maxStreamWords {
		t.Fatalf("%d words, want the cap %d", len(out.Words), maxStreamWords)
	}
	for _, i := range []int{0, 899, 900, 1800, maxStreamWords - 1} {
		w := out.Words[i]
		start, end := 1000+100*i, 1080+100*i
		if w.Text != fmt.Sprintf("w%d", i) || w.StartMS == nil || *w.StartMS != start || w.EndMS == nil || *w.EndMS != end {
			t.Errorf("words[%d] = %s %v %v, want w%d %d-%d", i, w.Text, w.StartMS, w.EndMS, i, start, end)
		}
	}
	if !strings.HasPrefix(out.Text, "w0 w1 ") || !strings.HasSuffix(out.Text, fmt.Sprintf(" w%d", n-1)) {
		t.Errorf("text %.40s…%s, want every segment's words", out.Text, out.Text[max(0, len(out.Text)-20):])
	}
	if len(body) >= 1<<20 {
		t.Errorf("answer is %d bytes, want far under comart's 1 MiB limit", len(body))
	}
}

// appendDeepgramWords takes alternatives[0]'s words in Deepgram's order:
// punctuated_word trimmed, else word trimmed, a word with neither left out; a
// word keeps its timing, rounded to milliseconds, only when both ends are
// numbers, the start is not negative, the end is not before it and both fit;
// anything else is text only. An entry that is not a word object is left
// out, and the limit counts the words already in the list.
func TestAppendDeepgramWords(t *testing.T) {
	const msg = `{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"x","words":[
		{"word":"hello","punctuated_word":" Hello, ","start":0.01,"end":0.0199999},
		{"word":" plain ","start":1,"end":2},
		{"word":"blank","punctuated_word":"   ","start":2,"end":3},
		{"word":"","punctuated_word":"","start":3,"end":4},
		{"word":"  ","start":4,"end":5},
		{"punctuated_word":"Only","start":5,"end":6},
		{"word":"nulls","start":null,"end":null},
		{"word":"absent"},
		{"word":"startonly","start":1},
		{"word":"endonly","end":1},
		{"word":"negative","start":-0.0001,"end":1},
		{"word":"backwards","start":2,"end":1.9},
		{"word":"instant","start":3,"end":3},
		{"word":"huge","start":1,"end":1e300},
		{"word":"strings","start":"1","end":"2"},
		{"word":"8:37 pm","punctuated_word":"8:37 PM","start":6.3499994,"end":7.2},
		{"word":"badtype","punctuated_word":5,"start":1,"end":2},
		5, "loose", null, [],
		{"word":"last","start":9.0004999,"end":9.0005001}]},
		{"transcript":"other","words":[{"word":"other","start":0,"end":1}]}]}}`
	const all = `[{"text":"Hello,","start_ms":10,"end_ms":20},{"text":"plain","start_ms":1000,"end_ms":2000},` +
		`{"text":"blank","start_ms":2000,"end_ms":3000},{"text":"Only","start_ms":5000,"end_ms":6000},` +
		`{"text":"nulls"},{"text":"absent"},{"text":"startonly"},{"text":"endonly"},{"text":"negative"},` +
		`{"text":"backwards"},{"text":"instant","start_ms":3000,"end_ms":3000},{"text":"huge"},{"text":"strings"},` +
		`{"text":"8:37 PM","start_ms":6350,"end_ms":7200},{"text":"last","start_ms":9000,"end_ms":9001}]`
	for _, tc := range []struct {
		have  []streamWord
		limit int
		want  string
	}{
		{[]streamWord{}, 100, all},
		{[]streamWord{}, 2, `[{"text":"Hello,","start_ms":10,"end_ms":20},{"text":"plain","start_ms":1000,"end_ms":2000}]`},
		{[]streamWord{{Text: "before"}}, 2, `[{"text":"before"},{"text":"Hello,","start_ms":10,"end_ms":20}]`},
		{[]streamWord{{Text: "full"}}, 1, `[{"text":"full"}]`},
		{[]streamWord{}, 0, `[]`},
	} {
		b, err := json.Marshal(appendDeepgramWords(tc.have, []byte(msg), tc.limit))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("have %d, limit %d:\n%s\nwant %s", len(tc.have), tc.limit, b, tc.want)
		}
	}
	// Words that are not a list, and a message that is not JSON, add nothing.
	for _, bad := range []string{
		`{"channel":{"alternatives":[{"transcript":"x","words":"oops"}]}}`,
		`{"channel":{"alternatives":[{"transcript":"x","words":{"word":"x","start":1,"end":2}}]}}`,
		`{"channel":{"alternatives":[]}}`,
		`{"channel":{}}`,
		`not json`,
	} {
		if b, _ := json.Marshal(appendDeepgramWords([]streamWord{}, []byte(bad), 100)); string(b) != `[]` {
			t.Errorf("%s: %s, want []", bad, b)
		}
	}
}
