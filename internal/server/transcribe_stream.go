package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"ai-service/internal/config"
)

const (
	// maxStreamBytes bounds a streamed microphone recording. 25 MB is ample; a
	// 60 s WebM clip is well under 1 MB.
	maxStreamBytes = 25 << 20

	// The clients record MediaRecorder audio; ffmpeg decodes it to the PCM the
	// live endpoints require.
	streamSampleRate = 16000
	streamChannels   = 1

	// maxStreamWords caps the "words" list a ?words=1 answer carries. A take is
	// at most two minutes (AssemblyAI's live limit is 120 s; comart stops at
	// 119 s), and even fast speech is under five words a second, so a real
	// take has at most about 600. The cap is only there so a runaway provider
	// answer cannot grow ours without bound: comart drops a stream answer over
	// 1 MiB whole (STREAM_ANSWER_MAX in its app/main.js), transcript and all,
	// and 2000 words of ordinary length come to about 100 KB. Past the cap the
	// list stops; first_word_ms and last_word_ms still come from every word.
	maxStreamWords = 2000
)

var errStreamTooLarge = errors.New("stream too large")

// statusWriter records the status a handler answers with, for its request log
// line.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush keeps SSE handlers streaming when they write through this wrapper.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// streamMetrics is filled by the provider goroutines. audioBytes is the PCM
// sent to the provider, so its duration is independent of the compressed input
// format. audioDone is when the last input audio was decoded.
type streamMetrics struct {
	audioBytes atomic.Int64
	audioDone  atomic.Int64
}

func (m *streamMetrics) addAudio(n int) {
	if n > 0 {
		m.audioBytes.Add(int64(n))
	}
}

func (m *streamMetrics) markAudioDone() {
	m.audioDone.Store(time.Now().UnixNano())
}

func (m *streamMetrics) audioDuration() time.Duration {
	n := m.audioBytes.Load()
	if n <= 0 {
		return 0
	}
	seconds := float64(n) / float64(streamSampleRate*streamChannels*2)
	return time.Duration(seconds * float64(time.Second))
}

func (m *streamMetrics) postStop() (time.Duration, bool) {
	done := m.audioDone.Load()
	if done == 0 {
		return 0, false
	}
	return time.Since(time.Unix(0, done)), true
}

// countingWriter counts the PCM bytes ffmpeg writes into the provider request.
type countingWriter struct {
	w io.Writer
	m *streamMetrics
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.m.addAudio(n)
	return n, err
}

// cappedReader records whether a streamed body exceeded its limit. The caller
// is another goroutine (exec's copy into ffmpeg), so the flag is atomic.
type cappedReader struct {
	r        io.Reader
	max      int64
	read     int64
	tooLarge atomic.Bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read > c.max {
		c.tooLarge.Store(true)
		return n, errStreamTooLarge
	}
	return n, err
}

// handleTranscribeStream reads one recording as it arrives and pipes it through
// ffmpeg into the selected provider's live request. The HTTP body ending is the
// stop signal, so the client needs only one chunked POST and no extra
// protocol. Every transcribe provider must implement a live path; there is no
// batch fallback.
func (s *Server) handleTranscribeStream(w http.ResponseWriter, r *http.Request) {
	if !requireType(w, r, "an audio type", func(mt string) bool {
		return strings.HasPrefix(mt, "audio/") || strings.HasPrefix(mt, "video/")
	}) {
		return
	}
	provider := s.TranscribeProvider()
	if provider == "" {
		jsonError(w, "server not configured: neither ASSEMBLYAI_API_KEY nor DEEPGRAM_API_KEY is set", http.StatusInternalServerError)
		return
	}
	start := time.Now()
	contentType := r.Header.Get("Content-Type")
	sw := &statusWriter{ResponseWriter: w}
	metrics := &streamMetrics{}
	defer func() {
		postStop := "-"
		if d, ok := metrics.postStop(); ok {
			postStop = d.Round(time.Millisecond).String()
		}
		log.Printf("transcribe[%s]: type=%s status=%d audio=%s total=%s post-stop=%s",
			provider, contentType, sw.Status(),
			metrics.audioDuration().Round(10*time.Millisecond),
			time.Since(start).Round(time.Millisecond), postStop)
	}()
	body := &cappedReader{r: r.Body, max: maxStreamBytes}
	switch provider {
	case config.ProviderAssemblyAI:
		s.streamAssemblyAI(sw, r, body, metrics)
	case config.ProviderDeepgram:
		s.streamDeepgram(sw, r, body, metrics)
	default:
		jsonError(sw, "server not configured", http.StatusInternalServerError)
	}
}

// wantTimestamps reports whether the caller wants word timings. Only the exact
// values ?timestamps=0 and ?timestamps=false turn them off, for a caller that
// only inserts the text and never trims audio; no client sends them today,
// and the option is kept because it is cheap (comart's
// docs/word-timestamps.md weighs it for takes that play no clip). The
// alignment once cost about 0.1 s of post-stop wait on one 8 s clip
// (b63fe17); on Universal-3.6 Pro the log shows no measurable difference
// (README). No query, or any other value (FALSE, off, no, " 0"), keeps them
// on, so comart, which sends no timestamps query, keeps the timings
// its clip trim needs. Deepgram ignores it: its answer never has
// first_word_ms or last_word_ms.
func wantTimestamps(r *http.Request) bool {
	switch r.URL.Query().Get("timestamps") {
	case "0", "false":
		return false
	}
	return true
}

// wantWords reports whether the caller wants every word with its timing, not
// only first_word_ms and last_word_ms (2026-12-13). comart asks for it on every
// take (its headphones takes since then, its microphone takes since
// 2026-12-22): its cards loop one word, or a phrase, of the clip they play. AssemblyAI
// already times every word for the clip trim, so this costs no second
// transcription and no extra request. Only the exact value ?words=1 turns it on;
// no query or any other value (0, true, " 1", 01, Words=1) leaves the answer
// byte for byte as it was. Asking for the words
// asks AssemblyAI for timestamps even when the same request says
// timestamps=0, because the list is nothing but timings. Deepgram times every
// word in its final Results whatever is asked, so there the words cost
// nothing either and its request is the same with or without this (deepgram.go,
// appendDeepgramWords).
func wantWords(r *http.Request) bool {
	return r.URL.Query().Get("words") == "1"
}

// streamAssemblyAI pipes the incoming recording through ffmpeg into one
// persistent AssemblyAI /v1/transcribe/live request. The request body is
// multipart with config first and audio second, exactly as AssemblyAI requires.
func (s *Server) streamAssemblyAI(w http.ResponseWriter, r *http.Request, body *cappedReader, metrics *streamMetrics) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	words := wantWords(r)
	timestamps := wantTimestamps(r) || words

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if err != nil {
				_ = pw.CloseWithError(err)
			} else {
				_ = pw.Close()
			}
			done <- err
		}()

		configHeader := textproto.MIMEHeader{
			"Content-Disposition": {"form-data; name=\"config\""},
			"Content-Type":        {"application/json"},
		}
		part, e := mw.CreatePart(configHeader)
		if e != nil {
			err = e
			return
		}
		// timestamps: each word carries start/end in milliseconds. comart's
		// microphone card trims the leading silence to the first word's start,
		// which is the only honest T1 in a room with a fan and a clock in it
		// (measured, 2026-10-28: energy-only onset detection anchored on the
		// noise in 2 of 8 real recordings and left 2.4s and 4.9s of silence).
		// A caller that asks for timestamps=0 gets "timestamps":false, unless
		// it also asks for words=1, which is made of those timings.
		if _, e = fmt.Fprintf(part, `{"sample_rate":%d,"channels":%d,"timestamps":%t}`, streamSampleRate, streamChannels, timestamps); e != nil {
			err = e
			return
		}

		audioHeader := textproto.MIMEHeader{
			"Content-Disposition": {"form-data; name=\"audio\"; filename=\"audio.pcm\""},
			"Content-Type":        {"audio/pcm"},
		}
		part, e = mw.CreatePart(audioHeader)
		if e != nil {
			err = e
			return
		}

		cmd, stderr := pcmDecoder(ctx, body, &countingWriter{w: part, m: metrics})
		if e := cmd.Run(); e != nil {
			metrics.markAudioDone()
			err = fmt.Errorf("ffmpeg: %v: %s", e, strings.TrimSpace(stderr.String()))
			return
		}
		metrics.markAudioDone()
		err = mw.Close()
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, assemblyAILiveURL, pr)
	if err != nil {
		_ = pr.CloseWithError(err)
		<-done
		jsonError(w, "internal", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", s.cfg.AssemblyAIKey)
	req.Header.Set("X-AAI-Model", assemblyAIModel)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	res, doErr := s.httpShort.Do(req)
	if doErr != nil {
		_ = pr.CloseWithError(doErr)
	}
	streamErr := <-done

	if body.tooLarge.Load() {
		jsonError(w, "recording too long", http.StatusRequestEntityTooLarge)
		return
	}
	// The upload failed by itself (ffmpeg could not decode it), and the request
	// with it. When the request fails first, the pipe hands doErr back instead.
	if doErr != nil && streamErr != doErr && errors.Is(doErr, streamErr) {
		jsonErrorDetail(w, "could not stream the recording to AssemblyAI", http.StatusBadGateway, stderrTail(streamErr))
		return
	}
	if doErr != nil {
		jsonErrorDetail(w, "could not reach AssemblyAI", http.StatusBadGateway, doErr.Error())
		return
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	// Before streamErr: AssemblyAI may refuse a take while it is still being
	// sent, which ends the upload too, and its status is the reason.
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":            fmt.Sprintf("assemblyai returned %d", res.StatusCode),
			"assemblyAIStatus": res.StatusCode,
			"retryAfter":       headerOrNil(res.Header, "Retry-After"),
			"detail":           string(raw),
		})
		return
	}
	if streamErr != nil {
		jsonErrorDetail(w, "could not stream the recording to AssemblyAI", http.StatusBadGateway, stderrTail(streamErr))
		return
	}

	var out assemblyAIResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		jsonErrorDetail(w, "assemblyai returned unparseable JSON", http.StatusBadGateway, string(raw))
		return
	}
	answer := map[string]any{"text": strings.TrimSpace(out.Text)}
	if timestamps {
		if ms, ok := out.firstWordMS(); ok {
			answer["first_word_ms"] = ms
		}
		if ms, ok := out.lastWordMS(); ok {
			answer["last_word_ms"] = ms
		}
	}
	// The words, like the text, go only into the answer: the request log line
	// (handleTranscribeStream) carries timings and the status, never what was
	// said. A ?words=1 answer always has the key, [] when nothing was heard.
	if words {
		answer["words"] = out.wordTimings(maxStreamWords)
	}
	writeJSON(w, http.StatusOK, answer)
}

// stderrTail keeps an ffmpeg error readable; the full stderr can be long.
func stderrTail(err error) string {
	s := strings.TrimSpace(err.Error())
	const max = 600
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// pcmDecoder is ffmpeg turning a recording into the PCM both providers take.
func pcmDecoder(ctx context.Context, body io.Reader, out io.Writer) (*exec.Cmd, *bytes.Buffer) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-vn", "-ac", fmt.Sprint(streamChannels), "-ar", fmt.Sprint(streamSampleRate),
		"-f", "s16le", "-c:a", "pcm_s16le", "pipe:1",
	)
	stderr := &bytes.Buffer{}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = body, out, stderr
	return cmd, stderr
}
