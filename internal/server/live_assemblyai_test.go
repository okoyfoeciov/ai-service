package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ai-service/internal/config"
)

func aaiText(ws []aaiWord) string {
	var b []string
	for _, w := range ws {
		b = append(b, w.Text)
	}
	return strings.Join(b, " ")
}

func TestRestoreLost(t *testing.T) {
	mk := func(text string) (ws []aaiWord) {
		for i, w := range strings.Fields(text) {
			ws = append(ws, aaiWord{w, int64(i * 100), int64(i*100 + 90)})
		}
		return
	}
	for _, c := range []struct{ partial, final, want string }{
		{"Gained attention for disrupting", "", "Gained attention for disrupting"},
		{"Carolina.", "", ""}, // the tail of the turn before
		{"Dury Buscarin. U.S. stocks rose", "U.S. stocks rose again today.", "Dury Buscarin. U.S. stocks rose again today."},
		{"support of Israel and his", "support of Israel and his relationship", "support of Israel and his relationship"},
		{"relationship with Palestinians.", "a relationship with Palantir", "a relationship with Palantir"},
		{"", "Seattle", "Seattle"},
	} {
		got := restoreLost(mk(c.partial), mk(c.final))
		if aaiText(got) != c.want {
			t.Errorf("%q + %q = %q, want %q", c.partial, c.final, aaiText(got), c.want)
		}
		for i := 1; i < len(got); i++ {
			if got[i].Start < got[i-1].Start || got[i].End < got[i].Start {
				t.Errorf("%q: times run backwards: %v", c.want, got)
			}
		}
	}
}

func TestTurnCutterCutsAtAPauseOrAtFiveSeconds(t *testing.T) {
	loud, quiet := bytes.Repeat([]byte{0, 32}, aaiChunk/2), make([]byte, aaiChunk)
	var c turnCutter
	var cuts []int
	for i := 1; i <= 300; i++ {
		b := loud
		if i == 10 || i == 11 || i == 170 || i == 171 { // the first pause comes too early
			b = quiet
		}
		if c.feed(b) {
			cuts = append(cuts, i)
		}
	}
	if fmt.Sprint(cuts) != "[100 171 271]" {
		t.Errorf("cuts at chunks %v", cuts)
	}
}

// fakeAAI answers every ForceEndpoint with a guess, the first word, and then one
// final: a word for each half second of the audio since the last one, timed on
// its own clock.
type fakeAAI struct {
	t                       *testing.T
	calls, open, terminated atomic.Int32
	dropAfter               int // finals the first call gives before it drops
}

func (f *fakeAAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "aai-key" || r.URL.Query().Get("mode") != "manual" {
		f.t.Errorf("asked with %v", r.URL.Query())
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.open.Add(1)
	defer f.open.Add(-1)
	defer conn.CloseNow()
	call, got, said, turn := f.calls.Add(1), 0, 0, 0
	for {
		typ, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			if len(b) != aaiChunk {
				f.t.Errorf("a message of %d bytes", len(b))
			}
			got += len(b)
			continue
		}
		var m struct{ Type string }
		json.Unmarshal(b, &m)
		switch m.Type {
		case "Terminate":
			f.terminated.Add(1)
			conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"Termination"}`))
			conn.Close(websocket.StatusNormalClosure, "")
			return
		case "ForceEndpoint":
			words := []aaiWord{}
			for ; (said+1)*liveSTTBPS/2 <= got; said++ {
				words = append(words, aaiWord{"secret", int64(said*500 + 100), int64(said*500 + 400)})
			}
			for _, end := range []bool{false, true} {
				some := words
				if !end {
					some = words[:min(1, len(words))]
				}
				out, _ := json.Marshal(map[string]any{"type": "Turn", "turn_order": turn, "end_of_turn": end, "words": some})
				conn.Write(r.Context(), websocket.MessageText, out)
			}
			if turn++; call == 1 && turn == f.dropAfter {
				return
			}
		}
	}
}

// One recognizer for 60 s of audio, which arrives at once: a drop, then a tray
// pick to Deepgram and back. No word may be lost, doubled or mistimed, and
// every AssemblyAI session that did not drop must be told it is over.
func TestLiveAssemblyAIReconnectsAndSwitches(t *testing.T) {
	aai := &fakeAAI{t: t, dropAfter: 2}
	up := httptest.NewServer(aai)
	defer up.Close()
	dgCalls := atomic.Int32{}
	dg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		dgCalls.Add(1)
		for got, said := 0, 0; ; {
			typ, b, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				got += len(b)
			}
			for ; got >= (said+1)*liveSTTBPS/2; said++ {
				at := float64(said) / 2
				conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(
					`{"type":"Results","is_final":true,"start":%g,"duration":0.5,"channel":{"alternatives":[{"words":[{"word":"secret","start":%g,"end":%g}]}]}}`, at, at+0.1, at+0.4)))
			}
		}
	}))
	defer dg.Close()
	oldA, oldD := assemblyAIStreamURL, deepgramLiveURL
	assemblyAIStreamURL, deepgramLiveURL = "ws"+strings.TrimPrefix(up.URL, "http"), "ws"+strings.TrimPrefix(dg.URL, "http")
	defer func() { assemblyAIStreamURL, deepgramLiveURL = oldA, oldD }()

	s := &Server{cfg: config.Config{AssemblyAIKey: "aai-key", DeepgramAPIKey: "dg-key", LiveProvider: config.ProviderAssemblyAI},
		liveProviders: []string{config.ProviderDeepgram, config.ProviderAssemblyAI}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out := &liveOut{ch: make(chan liveFrame, liveQueue), cancel: cancel, repick: make(chan struct{}, 1)}
	s.openLive(out)
	ring := newPCMRing(liveRingBytes)
	loud := bytes.Repeat([]byte{0, 32}, liveSTTBPS/2)
	write := func(secs int) {
		for range secs {
			ring.write(loud)
		}
	}
	var stats liveStats
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); s.runLiveSTT(ctx, out, ring, &stats, liveHow{from: liveSTTStart}) }()

	var starts []int64
	lost := 0
	until := func(ms int64) {
		t.Helper()
		for len(starts) == 0 || starts[len(starts)-1] < ms {
			select {
			case f := <-out.ch:
				var m struct {
					T     string
					OK    bool
					Words []liveWord
				}
				json.Unmarshal(f.data, &m)
				if m.T == "stt" && !m.OK {
					lost++
				}
				for _, w := range m.Words {
					starts = append(starts, w.StartMS)
				}
			case <-ctx.Done():
				t.Fatalf("stopped at %v", starts)
			}
		}
	}
	write(33) // from 6 s: turns at 11, 16 (dropped after it), 21, 26, 31
	until(30600)
	if !s.SetLiveProvider(config.ProviderDeepgram) {
		t.Fatal("not switched")
	}
	until(32600)
	s.SetLiveProvider(config.ProviderAssemblyAI)
	write(27)
	until(57600)
	if s.SetLiveProvider(config.ProviderClaude) {
		t.Error("took a provider that is none")
	}
	cancel()
	wg.Wait()
	for i, at := range starts {
		if want := int64(6100 + 500*i); at != want {
			t.Fatalf("word %d at %d ms, want %d: %v", i, at, want, starts)
		}
	}
	if aai.calls.Load() != 3 || dgCalls.Load() != 1 || stats.sttReconnects.Load() != 1 || stats.sttSwitches.Load() != 2 {
		t.Errorf("AssemblyAI %d, Deepgram %d, reconnects %d, switches %d", aai.calls.Load(), dgCalls.Load(), stats.sttReconnects.Load(), stats.sttSwitches.Load())
	}
	if lost != 1 {
		t.Errorf("told of %d losses: a switch is none", lost)
	}
	for end := time.Now().Add(3 * time.Second); aai.open.Load() != 0 || aai.terminated.Load() != 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d sessions open (billed), %d told to end", aai.open.Load(), aai.terminated.Load())
		}
	}
}
