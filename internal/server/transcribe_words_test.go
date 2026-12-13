package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"ai-service/internal/config"
)

// ?words=1 on /api/transcribe/stream (2026-12-13): comart's listening card
// asks for every word's timing so the reader can loop one word or a phrase of
// the clip. These tests pin the answer's shape, that every other caller's
// answer is byte for byte what it was, and that the words never reach the log.

// wordsFixture is the fake AssemblyAI's answer: an aligned word, one it could
// not align (no start, no end, as AssemblyAI sends it), and another aligned
// word. The words are ones no log line could carry by accident, so the log
// check below means something.
const wordsFixture = `{"text":"Quokkas ahem marmalade.","words":[
	{"text":"Quokkas","start":1200,"end":1500},
	{"text":"ahem"},
	{"text":"marmalade.","start":1510,"end":1900}]}`

// The answers to wordsFixture before ?words=1 existed (0c0ec04): writeJSON
// marshals a map, so its keys come sorted and these bytes are exact.
const (
	todayWithTimings = `{"first_word_ms":1200,"last_word_ms":1900,"text":"Quokkas ahem marmalade."}`
	todayTextOnly    = `{"text":"Quokkas ahem marmalade."}`
	configTimings    = `{"sample_rate":16000,"channels":1,"timestamps":true}`
	configNoTimings  = `{"sample_rate":16000,"channels":1,"timestamps":false}`
)

// fakeAssemblyAI points the live URL at a local server that answers every
// request with answer, and returns a Server using it plus the config parts it
// received, one per request. Nothing leaves the machine.
func fakeAssemblyAI(t *testing.T, answer string) (*Server, <-chan string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	configs := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			t.Errorf("MultipartReader: %v", err)
			return
		}
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("NextPart: %v", err)
				return
			}
			b, _ := io.ReadAll(p)
			if p.FormName() == "config" {
				// Never block: a case that failed early must not hang the next.
				select {
				case configs <- string(b):
				default:
					t.Errorf("unread config part left over: %s", b)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	oldURL := assemblyAILiveURL
	assemblyAILiveURL = srv.URL
	t.Cleanup(func() { assemblyAILiveURL = oldURL })
	return &Server{
		cfg: config.Config{
			AssemblyAIKey:      "aai-key",
			TranscribeProvider: config.ProviderAssemblyAI,
		},
		httpShort: srv.Client(),
	}, configs
}

// postStream sends testWAV to the stream route with query and returns the
// answer's body and the config part AssemblyAI received.
func postStream(t *testing.T, s *Server, configs <-chan string, query string) (body, cfg string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/transcribe/stream"+query, bytes.NewReader(testWAV()))
	req.Host = "127.0.0.1:8770"
	req.Header.Set("Content-Type", "audio/wav")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	// Take the config before any Fatal, so none is left for the next case.
	select {
	case cfg = <-configs:
	default:
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if cfg == "" {
		t.Fatal("AssemblyAI received no config part")
	}
	return rec.Body.String(), cfg
}

func queryName(q string) string {
	if q == "" {
		return "no query"
	}
	return q
}

// Without exactly ?words=1 the provider request and the answer are what they
// were before the option existed, byte for byte, whatever else is sent.
func TestTranscribeStreamWithoutWordsIsUnchanged(t *testing.T) {
	s, configs := fakeAssemblyAI(t, wordsFixture)
	for _, tc := range []struct {
		query, wantConfig, wantBody string
	}{
		{"", configTimings, todayWithTimings},
		{"?words=0", configTimings, todayWithTimings},
		{"?words=true", configTimings, todayWithTimings},
		{"?words=%201", configTimings, todayWithTimings},
		{"?words=1%20", configTimings, todayWithTimings},
		{"?words=01", configTimings, todayWithTimings},
		{"?words=yes", configTimings, todayWithTimings},
		{"?words=", configTimings, todayWithTimings},
		{"?words", configTimings, todayWithTimings},
		{"?Words=1", configTimings, todayWithTimings},
		{"?timestamps=1&words=0", configTimings, todayWithTimings},
		{"?timestamps=0", configNoTimings, todayTextOnly},
		{"?timestamps=false", configNoTimings, todayTextOnly},
		{"?timestamps=0&words=0", configNoTimings, todayTextOnly},
		{"?timestamps=0&words=true", configNoTimings, todayTextOnly},
		{"?timestamps=0&words=%201", configNoTimings, todayTextOnly},
	} {
		t.Run(queryName(tc.query), func(t *testing.T) {
			body, cfg := postStream(t, s, configs, tc.query)
			if cfg != tc.wantConfig {
				t.Errorf("config part %s, want %s", cfg, tc.wantConfig)
			}
			if body != tc.wantBody {
				t.Errorf("answer %s, want exactly %s", body, tc.wantBody)
			}
		})
	}
}

// lockedBuffer is a log destination the test can read while a server
// goroutine might still write to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ?words=1 adds "words" to today's answer: every word in AssemblyAI's order,
// start_ms/end_ms in first_word_ms's time base (milliseconds from the first
// sample, passed through as AssemblyAI sent them), and a word it could not
// align as text only. It asks AssemblyAI for timestamps even beside
// timestamps=0, and nothing of the words or the text reaches the log.
func TestTranscribeStreamWordsQuery(t *testing.T) {
	logs := &lockedBuffer{}
	prevLog := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	s, configs := fakeAssemblyAI(t, wordsFixture)
	const want = `{"first_word_ms":1200,"last_word_ms":1900,"text":"Quokkas ahem marmalade.","words":[` +
		`{"text":"Quokkas","start_ms":1200,"end_ms":1500},` +
		`{"text":"ahem"},` +
		`{"text":"marmalade.","start_ms":1510,"end_ms":1900}]}`
	queries := []string{
		"?words=1",
		"?words=1&timestamps=0",
		"?timestamps=0&words=1",
		"?timestamps=false&words=1",
		"?other=x&words=1",
	}
	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			body, cfg := postStream(t, s, configs, q)
			if cfg != configTimings {
				t.Errorf("config part %s, want %s (words=1 needs the timings)", cfg, configTimings)
			}
			if body != want {
				t.Errorf("answer %s\nwant exactly %s", body, want)
			}
			// The shape a client decodes: text always, both times or neither.
			var out struct {
				Words []map[string]json.RawMessage `json:"words"`
			}
			if err := json.Unmarshal([]byte(body), &out); err != nil {
				t.Fatalf("answer is not JSON: %v", err)
			}
			for i, w := range out.Words {
				_, hasStart := w["start_ms"]
				_, hasEnd := w["end_ms"]
				wantKeys := 1
				if hasStart {
					wantKeys = 3
				}
				if _, ok := w["text"]; !ok || hasStart != hasEnd || len(w) != wantKeys {
					t.Errorf("words[%d] = %v, want text plus both of start_ms/end_ms or neither", i, w)
				}
			}
		})
	}

	got := logs.String()
	if n := strings.Count(got, "transcribe[assemblyai]: type=audio/wav status=200"); n != len(queries) {
		t.Fatalf("captured %d request log lines, want %d; log:\n%s", n, len(queries), got)
	}
	for _, said := range []string{"quokkas", "ahem", "marmalade", "start_ms", "end_ms"} {
		if strings.Contains(strings.ToLower(got), said) {
			t.Errorf("log carries %q:\n%s", said, got)
		}
	}
}

// A ?words=1 answer always has the key: [] when AssemblyAI heard nothing, not
// null and not missing, so a client can tell "no words" from "not asked".
func TestTranscribeStreamWordsQueryWithNoWords(t *testing.T) {
	s, configs := fakeAssemblyAI(t, `{"text":""}`)
	if body, _ := postStream(t, s, configs, "?words=1"); body != `{"text":"","words":[]}` {
		t.Errorf("answer %s, want {\"text\":\"\",\"words\":[]}", body)
	}
	if body, _ := postStream(t, s, configs, ""); body != `{"text":""}` {
		t.Errorf("answer without words=1 %s, want {\"text\":\"\"}", body)
	}
}

// The list stops at maxStreamWords; first_word_ms and last_word_ms still come
// from every word AssemblyAI sent, as they did before the list existed.
func TestTranscribeStreamWordsCap(t *testing.T) {
	const n = maxStreamWords + 5
	words := make([]string, n)
	parts := make([]string, n)
	for i := range n {
		words[i] = fmt.Sprintf("w%d", i)
		parts[i] = fmt.Sprintf(`{"text":"w%d","start":%d,"end":%d}`, i, 1000+100*i, 1080+100*i)
	}
	fixture := fmt.Sprintf(`{"text":%q,"words":[%s]}`, strings.Join(words, " "), strings.Join(parts, ","))
	s, configs := fakeAssemblyAI(t, fixture)

	body, _ := postStream(t, s, configs, "?words=1")
	var out struct {
		FirstWordMS int          `json:"first_word_ms"`
		LastWordMS  int          `json:"last_word_ms"`
		Words       []streamWord `json:"words"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("answer is not JSON: %v", err)
	}
	if len(out.Words) != maxStreamWords {
		t.Fatalf("%d words, want the cap %d", len(out.Words), maxStreamWords)
	}
	for _, i := range []int{0, maxStreamWords - 1} {
		w := out.Words[i]
		if w.Text != fmt.Sprintf("w%d", i) || w.StartMS == nil || *w.StartMS != 1000+100*i || w.EndMS == nil || *w.EndMS != 1080+100*i {
			t.Errorf("words[%d] = %s %v %v, want the provider's word %d", i, w.Text, w.StartMS, w.EndMS, i)
		}
	}
	if out.FirstWordMS != 1000 || out.LastWordMS != 1080+100*(n-1) {
		t.Errorf("first_word_ms %d, last_word_ms %d, want 1000 and %d (from every word, not the capped list)",
			out.FirstWordMS, out.LastWordMS, 1080+100*(n-1))
	}
	// comart drops a stream answer over 1 MiB whole (STREAM_ANSWER_MAX).
	if len(body) >= 1<<20 {
		t.Errorf("answer is %d bytes, want far under comart's 1 MiB limit", len(body))
	}

	if body, _ := postStream(t, s, configs, ""); strings.Contains(body, `"words"`) {
		t.Errorf("answer without words=1 carries words: %.200s…", body)
	}
}

// wordTimings keeps AssemblyAI's order, trims each word, leaves out words with
// no text, and gives a word its timing only when both ends are there and make
// sense; the cap counts the words it keeps.
func TestWordTimings(t *testing.T) {
	var r assemblyAIResponse
	if err := json.Unmarshal([]byte(`{"words":[
		{"text":" Hello ","start":10,"end":20},
		{"text":"","start":21,"end":22},
		{"text":"  ","start":23,"end":24},
		{"text":"nulls","start":null,"end":null},
		{"text":"absent"},
		{"text":"startonly","start":30},
		{"text":"endonly","end":40},
		{"text":"negative","start":-5,"end":40},
		{"text":"backwards","start":60,"end":50},
		{"text":"instant","start":70,"end":70},
		{"text":"early","start":5,"end":8}]}`), &r); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		limit int
		want  string
	}{
		{100, `[{"text":"Hello","start_ms":10,"end_ms":20},{"text":"nulls"},{"text":"absent"},` +
			`{"text":"startonly"},{"text":"endonly"},{"text":"negative"},{"text":"backwards"},` +
			`{"text":"instant","start_ms":70,"end_ms":70},{"text":"early","start_ms":5,"end_ms":8}]`},
		{2, `[{"text":"Hello","start_ms":10,"end_ms":20},{"text":"nulls"}]`},
		{0, `[]`},
	} {
		b, err := json.Marshal(r.wordTimings(tc.limit))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("limit %d: %s\nwant %s", tc.limit, b, tc.want)
		}
	}
	if b, _ := json.Marshal(assemblyAIResponse{}.wordTimings(maxStreamWords)); string(b) != `[]` {
		t.Errorf("no words: %s, want []", b)
	}
}
