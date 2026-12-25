package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ai-service/internal/config"
)

// fakeInterims is a Deepgram that hears a word every 500 ms of sound: the odd
// ones first as an interim, then both as a final. Silence says nothing.
type fakeInterims struct {
	calls, open atomic.Int32
	optedOut    atomic.Bool
}

func (f *fakeInterims) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.calls.Add(1)
	f.open.Add(1)
	f.optedOut.Store(r.URL.Query().Get("mip_opt_out") == "true")
	defer f.open.Add(-1)
	defer conn.CloseNow()
	const step = liveSTTBPS / 2
	for got, said := 0, 0; ; {
		typ, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary || silent(b) {
			continue
		}
		got += len(b)
		for ; got >= (said+1)*step; said++ {
			first := said / 2 * 2
			words := []string{}
			for i := first; i <= said; i++ {
				words = append(words, fmt.Sprintf(`{"word":"secret%d","start":%g,"end":%g}`, i, float64(i)/2+0.1, float64(i)/2+0.4))
			}
			conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(
				`{"type":"Results","is_final":%t,"start":%d,"duration":%g,"channel":{"alternatives":[{"words":[%s]}]}}`,
				said%2 == 1, said/2, float64(said%2+1)/2, strings.Join(words, ","))))
		}
	}
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

// The whole route: words as they are heard, no recognizer while nothing
// plays, and none left when the client goes.
func TestLivePC(t *testing.T) {
	dg := &fakeInterims{}
	up := httptest.NewServer(dg)
	defer up.Close()
	old := deepgramLiveURL
	deepgramLiveURL = "ws" + strings.TrimPrefix(up.URL, "http")
	defer func() { deepgramLiveURL = old }()
	var logged syncBuffer
	log.SetOutput(&logged)
	defer log.SetOutput(io.Discard)

	for _, ending := range []string{"the client leaves", "the server closes"} {
		t.Run(ending, func(t *testing.T) {
			dg.calls.Store(0)
			s := &Server{cfg: config.Config{DeepgramAPIKey: "dg-key", LiveProvider: config.ProviderDeepgram}}
			served := make(chan struct{})
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(served)
				r.Host = "127.0.0.1:8770"
				s.ServeHTTP(w, r)
			}))
			defer front.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			body, pcm := io.Pipe()
			defer pcm.Close()
			loud := bytes.Repeat([]byte{0, 32}, liveSTTBPS/2)
			play := func(secs int, second []byte) {
				t.Helper()
				for range secs {
					if _, err := pcm.Write(second); err != nil {
						t.Fatal(err)
					}
				}
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/api/live", body)
			req.Header.Set("Content-Type", livePCType)
			res, err := http.DefaultClient.Do(req) // answered before any sound is sent
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			hears := func(want ...string) {
				t.Helper()
				for _, w := range want {
					var head [5]byte
					if _, err := io.ReadFull(res.Body, head[:]); err != nil {
						t.Fatalf("waiting for %s: %v", w, err)
					}
					data := make([]byte, binary.BigEndian.Uint32(head[1:]))
					io.ReadFull(res.Body, data)
					var m struct {
						T     string
						Words []liveWord
					}
					json.Unmarshal(data, &m)
					got := m.T
					for _, w := range m.Words {
						got += fmt.Sprintf(" %s@%d", w.Text, w.StartMS)
					}
					if head[0] != liveJSON || got != w {
						t.Fatalf("got %d %q, want %q", head[0], got, w)
					}
				}
			}

			play(3, make([]byte, liveSTTBPS))
			if n := dg.calls.Load(); n != 0 {
				t.Fatalf("%d recognizers before any sound", n)
			}
			play(2, loud)
			hears("interim secret0@100", "words secret0@100 secret1@600", "interim secret2@1100", "words secret2@1100 secret3@1600")
			play(19, make([]byte, liveSTTBPS))
			if dg.open.Load() != 1 {
				t.Fatal("hung up during a pause")
			}
			play(2, make([]byte, liveSTTBPS))
			within(t, "hung up in a long silence", func() bool { return dg.open.Load() == 0 })
			play(60, make([]byte, liveSTTBPS))
			play(1, loud)
			hears("interim secret0@22100", "words secret0@22100 secret1@22600") // 2 s of sound, 20 of silence
			if n := dg.calls.Load(); n != 2 {
				t.Errorf("%d recognizers", n)
			}
			if !dg.optedOut.Load() {
				t.Error("the PC's sound may be trained on")
			}
			if ending == "the client leaves" {
				cancel()
			} else {
				s.EndLive() // with a read of the upload waiting
			}
			select {
			case <-served:
			case <-time.After(5 * time.Second):
				t.Fatal("the route outlived its client")
			}
			within(t, "nothing billed after the end", func() bool { return dg.open.Load() == 0 })
		})
	}
	if out := logged.String(); strings.Contains(out, "ecret") || !strings.Contains(out, "source=pc") {
		t.Errorf("log: %s", out)
	}
}

// A refusal is answered while the client is still uploading.
func TestLivePCRefusedWithoutAKey(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:8770"
		(&Server{}).ServeHTTP(w, r)
	}))
	defer front.Close()
	body, pcm := io.Pipe()
	defer pcm.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/api/live", body)
	req.Header.Set("Content-Type", livePCType)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Error(res.StatusCode)
	}
}

// A minute behind (a long outage): only the last seconds are captioned.
func TestLivePCReplaysLittle(t *testing.T) {
	up := httptest.NewServer(&fakeInterims{})
	defer up.Close()
	old := deepgramLiveURL
	deepgramLiveURL = "ws" + strings.TrimPrefix(up.URL, "http")
	defer func() { deepgramLiveURL = old }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s := &Server{cfg: config.Config{DeepgramAPIKey: "dg-key", LiveProvider: config.ProviderDeepgram}}
	out := &liveOut{ch: make(chan liveFrame, liveQueue), cancel: cancel, repick: make(chan struct{}, 1)}
	ring := newPCMRing(liveRingBytes)
	ring.write(bytes.Repeat([]byte{0, 32}, 30*liveSTTBPS))
	var stats liveStats
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); s.runLiveSTT(ctx, out, ring, &stats, liveHow{now: true}) }()
	var starts []int64
	for len(starts) < 10 {
		select {
		case f := <-out.ch:
			var m struct {
				T     string
				Words []liveWord
			}
			if json.Unmarshal(f.data, &m); m.T == "words" {
				for _, w := range m.Words {
					starts = append(starts, w.StartMS)
				}
			}
		case <-ctx.Done():
			t.Fatal(starts)
		}
	}
	cancel()
	wg.Wait()
	if !slices.IsSorted(starts) || starts[0] != 55100 {
		t.Error(starts)
	}
}

// hearing runs runPC on what the test writes, against a provider's recognizer,
// and returns the frames it sends.
func hearing(t *testing.T, provider string, recognizer http.Handler) (*io.PipeWriter, func(want ...string)) {
	up := httptest.NewServer(recognizer)
	t.Cleanup(up.Close)
	oldD, oldA := deepgramLiveURL, assemblyAIStreamURL
	deepgramLiveURL = "ws" + strings.TrimPrefix(up.URL, "http")
	assemblyAIStreamURL = deepgramLiveURL
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	s := &Server{cfg: config.Config{DeepgramAPIKey: "dg-key", AssemblyAIKey: "aai-key", LiveProvider: provider}}
	out := &liveOut{ch: make(chan liveFrame, liveQueue), cancel: cancel, repick: make(chan struct{}, 1)}
	body, pcm := io.Pipe()
	ended := make(chan struct{})
	go func() { defer close(ended); s.runPC(ctx, body, out, newPCMRing(liveRingBytes), &liveStats{}) }()
	t.Cleanup(func() { pcm.Close(); cancel(); <-ended; deepgramLiveURL, assemblyAIStreamURL = oldD, oldA })
	return pcm, func(want ...string) {
		t.Helper()
		for _, w := range want {
			select {
			case f := <-out.ch:
				if string(f.data) != w {
					t.Fatalf("got %s, want %s", f.data, w)
				}
			case <-ctx.Done():
				t.Fatal("never: " + w)
			}
		}
	}
}

// A guess past the end of a final span is still on the client's screen. When
// it was nothing, the client is told, once; so is a guess inside a span whose
// final has no words.
func TestLivePCTakesBackAGuess(t *testing.T) {
	result := func(final bool, start, duration float64, words string) []byte {
		return []byte(fmt.Sprintf(`{"type":"Results","is_final":%t,"start":%g,"duration":%g,"channel":{"alternatives":[{"words":[%s]}]}}`, final, start, duration, words))
	}
	const hello, ghost = `{"word":"hello","start":0.5,"end":0.9}`, `{"word":"ghost","start":1.7,"end":1.95}`
	pcm, hears := hearing(t, config.ProviderDeepgram, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.Read(r.Context())
		for _, m := range [][]byte{
			result(false, 0, 2, hello+","+ghost), result(true, 0, 1.6, hello),
			result(false, 1.6, 1, ""), result(false, 1.6, 2, ""), result(true, 1.6, 2, ""),
			result(false, 3.6, 1, `{"word":"next","start":4,"end":4.2}`), result(true, 3.6, 1, ""),
		} {
			conn.Write(r.Context(), websocket.MessageText, m)
		}
		conn.CloseRead(r.Context())
		<-r.Context().Done()
	}))
	pcm.Write(bytes.Repeat([]byte{0, 32}, liveSTTBPS/2))
	hears(`{"t":"interim","to":2000,"words":[{"w":"hello","s":500,"e":900},{"w":"ghost","s":1700,"e":1950}]}`,
		`{"t":"words","to":1600,"words":[{"w":"hello","s":500,"e":900}]}`,
		`{"t":"interim","to":2600,"words":[]}`,
		`{"t":"interim","to":4600,"words":[{"w":"next","s":4000,"e":4200}]}`,
		`{"t":"words","to":4600,"words":[]}`)
}

// AssemblyAI's guesses go out too.
func TestLivePCAssemblyAI(t *testing.T) {
	pcm, hears := hearing(t, config.ProviderAssemblyAI, &fakeAAI{t: t})
	// Exactly 5 s: enough for a turn, and no more than liveReplay, or the start
	// would depend on which goroutine is first.
	pcm.Write(bytes.Repeat([]byte{0, 32}, liveReplay/2))
	hears(`{"t":"interim","to":400,"words":[{"w":"secret","s":100,"e":400}]}`)
}

// A recognizer that is lost and then not needed any more is not lost.
func TestLivePCLostThenIdle(t *testing.T) {
	pcm, hears := hearing(t, config.ProviderDeepgram, http.NotFoundHandler())
	pcm.Write(bytes.Repeat([]byte{0, 32}, liveSTTBPS/2))
	hears(`{"ok":false,"t":"stt"}`)
	pcm.Write(make([]byte, 21*liveSTTBPS))
	hears(`{"ok":true,"t":"stt"}`)
}

// An upload that stops coming, without ending, does not keep a recognizer.
func TestLivePCStalled(t *testing.T) {
	old := livePCStall
	livePCStall = 300 * time.Millisecond
	t.Cleanup(func() { livePCStall = old }) // after hearing's own, which ends runPC
	dg := &fakeInterims{}
	pcm, _ := hearing(t, config.ProviderDeepgram, dg)
	loud := bytes.Repeat([]byte{0, 32}, liveSTTBPS/2)
	for range 12 { // twice the stall, and no gap in it
		pcm.Write(loud[:liveSTTBPS/20])
		time.Sleep(50 * time.Millisecond)
	}
	if n := dg.calls.Load(); n != 1 {
		t.Fatalf("%d recognizers for steady sound", n)
	}
	within(t, "hung up in a stall", func() bool { return dg.open.Load() == 0 })
	pcm.Write(loud)
	within(t, "back with the sound", func() bool { return dg.calls.Load() == 2 })
}
