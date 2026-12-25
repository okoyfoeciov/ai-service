package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ai-service/internal/config"
)

// testMP3 is secs of a sweep: no two frames alike.
func testMP3(t *testing.T, secs int) []byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi",
		"-i", fmt.Sprintf("aevalsrc=0.3*sin(300*t+40*t*t):s=44100:d=%d", secs),
		"-ac", "2", "-b:a", "96k", "-id3v2_version", "0", "-write_xing", "0", "-f", "mp3", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mp3Frames(b []byte) [][]byte {
	var p mp3Parser
	return p.feed(b)
}

func TestMP3ParserFindsEveryFrameFromAnyByte(t *testing.T) {
	mp3 := testMP3(t, 3)
	whole := mp3Frames(mp3)
	if len(whole) < 100 || !bytes.Equal(bytes.Join(whole, nil), mp3[:len(bytes.Join(whole, nil))]) {
		t.Fatalf("%d frames, not the stream itself", len(whole))
	}
	var p mp3Parser
	var got [][]byte
	for _, b := range mp3[len(whole[0])+7:] { // mid-frame, a byte at a time
		got = append(got, p.feed([]byte{b})...)
	}
	if len(got) != len(whole)-2 || !bytes.Equal(got[0], whole[2]) {
		t.Fatalf("joined mid-frame: %d frames of %d", len(got), len(whole))
	}
}

func TestSplicerJoinsOverlapsAndCountsGaps(t *testing.T) {
	frames := mp3Frames(testMP3(t, 12))
	for _, c := range []struct {
		name       string
		stop, back int // the first connection's end, the second's start
		gaps       int64
	}{{"overlap", 150, 60, 0}, {"gap", 100, 180, 1}} {
		var out bytes.Buffer
		sp := &splicer{out: &out, seed: maphash.MakeSeed()}
		for _, f := range frames[:c.stop] {
			sp.frame(f)
		}
		sp.reconnected()
		for _, f := range frames[c.back:] {
			sp.frame(f)
		}
		want := bytes.Join(frames, nil)
		if c.gaps > 0 {
			want = append(bytes.Join(frames[:c.stop], nil), bytes.Join(frames[c.back:], nil)...)
		}
		if sp.gaps != c.gaps || !bytes.Equal(out.Bytes(), want) {
			t.Errorf("%s: gaps=%d, %d bytes, want %d", c.name, sp.gaps, out.Len(), len(want))
		}
	}
}

func TestPCMRingReadsBackAndSkipsWhatIsGone(t *testing.T) {
	r := newPCMRing(10)
	r.write([]byte("abcdefgh"))
	r.write([]byte("ijklm"))
	pos, b, _ := r.read(context.Background(), 5, 3)
	if pos != 5 || string(b) != "fgh" {
		t.Errorf("read %q at %d", b, pos)
	}
	if pos, b, _ = r.read(context.Background(), 0, 3); pos != 3 || string(b) != "def" {
		t.Errorf("after it left the ring: %q at %d", b, pos)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, _, err := r.read(ctx, 13, 1); err == nil {
		t.Error("read past the end did not wait")
	}
}

func liveRequest(ctx context.Context, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/live", strings.NewReader(body)).WithContext(ctx)
	req.Host = "127.0.0.1:8770"
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestLiveRefusals(t *testing.T) {
	s := &Server{}
	status := func(req *http.Request) int {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	ok := `{"station":"npr"}`
	plain := liveRequest(t.Context(), ok)
	plain.Header.Set("Content-Type", "text/plain")
	if got := status(plain); got != http.StatusUnsupportedMediaType {
		t.Errorf("a web page's simple POST: %d", got)
	}
	get := liveRequest(t.Context(), "")
	get.Method = http.MethodGet
	if got := status(get); got != http.StatusNotFound && got != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", got)
	}
	if got := status(liveRequest(t.Context(), `{"station":"http://x"}`)); got != http.StatusBadRequest {
		t.Errorf("unknown station: %d", got)
	}
	if got := status(liveRequest(t.Context(), ok)); got != http.StatusServiceUnavailable {
		t.Errorf("no key: %d", got)
	}
}

// The whole route against a fake station that drops its first listener and a
// fake Deepgram that drops its first caller. Every 500 ms of audio is one
// final word named after its own time, so a word lost, doubled or mistimed
// by either reconnect shows.
func TestLiveSurvivesBothReconnects(t *testing.T) {
	t.Run("then the client leaves", func(t *testing.T) { testLive(t, false) })
	t.Run("then the server closes", func(t *testing.T) { testLive(t, true) })
}

func testLive(t *testing.T, closing bool) {
	mp3 := testMP3(t, 20)
	frames := mp3Frames(mp3)
	var stations, calls, open atomic.Int32
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, to := 0, len(frames)
		if stations.Add(1) == 1 {
			to = 400 // ~10.4 s, then the line drops
		} else {
			from = 250
		}
		w.Write(bytes.Join(frames[from:to], nil))
		w.(http.Flusher).Flush()
		if to == len(frames) {
			<-r.Context().Done()
		}
	}))
	defer station.Close()
	dg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		open.Add(1)
		defer open.Add(-1)
		defer conn.CloseNow()
		call := calls.Add(1)
		if r.URL.Query().Has("mip_opt_out") {
			t.Error("the radio is not private")
		}
		const step = liveSTTBPS / 2
		for got, said := 0, 0; ; {
			typ, b, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			got += len(b)
			for ; got >= (said+1)*step; said++ {
				at := float64(said) / 2
				conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf( // a guess, which the radio must not send
					`{"type":"Results","is_final":false,"start":%g,"duration":0.4,"channel":{"alternatives":[{"words":[{"word":"guess","start":%g,"end":%g}]}]}}`,
					at, at+0.1, at+0.3)))
				conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(
					`{"type":"Results","is_final":true,"start":%g,"duration":0.5,"channel":{"alternatives":[{"words":[{"word":"secret","punctuated_word":"Secret,","start":%g,"end":%g}]}]}}`,
					at, at+0.1, at+0.4)))
				if call == 1 && said == 5 {
					return
				}
			}
		}
	}))
	defer dg.Close()
	oldURL, oldNPR := deepgramLiveURL, liveStations["npr"]
	deepgramLiveURL, liveStations["npr"] = "ws"+strings.TrimPrefix(dg.URL, "http"), station.URL
	defer func() { deepgramLiveURL, liveStations["npr"] = oldURL, oldNPR }()
	var logged syncBuffer
	log.SetOutput(&logged)
	defer log.SetOutput(io.Discard)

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
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/api/live", strings.NewReader(`{"station":"npr"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	pcm, starts := 0, []int64{}
	const wantPCM, wantWords = 19 * livePlayBPS, 26
	for pcm < wantPCM || len(starts) < wantWords {
		var head [5]byte
		if _, err := io.ReadFull(res.Body, head[:]); err != nil {
			t.Fatalf("after %d PCM bytes and %d words: %v", pcm, len(starts), err)
		}
		data := make([]byte, binary.BigEndian.Uint32(head[1:]))
		io.ReadFull(res.Body, data)
		if head[0] == livePCM {
			pcm += len(data)
			continue
		}
		var m struct {
			T     string
			Words []liveWord
		}
		if json.Unmarshal(data, &m) == nil && m.T == "interim" {
			t.Fatal("the radio got a guess")
		} else if m.T == "words" {
			for _, w := range m.Words {
				starts = append(starts, w.StartMS)
			}
		}
	}
	for i, at := range starts {
		if want := int64(6100 + 500*i); at < want-2 || at > want+2 {
			t.Fatalf("word %d at %d ms, want %d: %v", i, at, want, starts)
		}
	}
	if closing {
		s.EndLive()
	} else {
		cancel()
		res.Body.Close()
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the route outlived its client")
	}
	for end := time.Now().Add(3 * time.Second); open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("Deepgram is still connected (billed) after the client left")
		}
	}
	if stations.Load() != 2 || calls.Load() != 2 {
		t.Errorf("station connections %d, Deepgram connections %d", stations.Load(), calls.Load())
	}
	if out := logged.String(); strings.Contains(out, "ecret") || !strings.Contains(out, "gaps=0 stt_reconnects=1") {
		t.Errorf("log: %s", out)
	}
}

// playStation plays mp3 on the first connection and calls then after it; every
// later connection is refused.
func playStation(t *testing.T, mp3 []byte, then func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	var n atomic.Int32
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write(mp3)
		w.(http.Flusher).Flush()
		then(w, r)
	}))
	t.Cleanup(station.Close)
	old := liveStations["npr"]
	liveStations["npr"] = station.URL
	t.Cleanup(func() { liveStations["npr"] = old })
}

// A station that is away is not a recognizer that is gone. Deepgram never
// answers a KeepAlive, so taking them must be enough to stay connected.
func TestLiveKeepsDeepgramThroughAStationOutage(t *testing.T) {
	oldDead, oldKeep := liveDead, liveKeepAlive
	liveDead, liveKeepAlive = time.Second, 50*time.Millisecond
	t.Cleanup(func() { liveDead, liveKeepAlive = oldDead, oldKeep })
	playStation(t, testMP3(t, 10), func(http.ResponseWriter, *http.Request) {})
	var calls, keepAlives atomic.Int32
	s := deepgramThat(t, func(conn *websocket.Conn, r *http.Request) {
		calls.Add(1)
		for {
			typ, _, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageText {
				keepAlives.Add(1)
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second) // several times liveDead
	defer cancel()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, liveRequest(ctx, `{"station":"npr"}`))
	if calls.Load() != 1 || keepAlives.Load() < 10 || strings.Contains(rec.Body.String(), `"t":"stt"`) {
		t.Errorf("%d Deepgram connections, %d KeepAlives, told it was lost: %t",
			calls.Load(), keepAlives.Load(), strings.Contains(rec.Body.String(), `"t":"stt"`))
	}
}

// A line that died while the station was away takes KeepAlives like a live one.
// Once there is sound again, Deepgram's silence gives it away.
func TestLiveLeavesADeadDeepgramWhenTheSoundIsBack(t *testing.T) {
	oldKeep, oldAnswer := liveKeepAlive, liveAnswer
	// liveAnswer is the shorter: a KeepAlive after the burst below puts it off.
	liveKeepAlive, liveAnswer = 100*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { liveKeepAlive, liveAnswer = oldKeep, oldAnswer })
	frames := mp3Frames(testMP3(t, 20))
	var n atomic.Int32
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			w.Write(bytes.Join(frames[:400], nil))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Write(bytes.Join(frames[450:], nil))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(station.Close)
	old := liveStations["npr"]
	liveStations["npr"] = station.URL
	t.Cleanup(func() { liveStations["npr"] = old })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	s := deepgramThat(t, func(conn *websocket.Conn, r *http.Request) {
		if calls.Add(1) == 2 {
			cancel()
			return
		}
		for { // takes everything, answers nothing
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	})
	s.ServeHTTP(httptest.NewRecorder(), liveRequest(ctx, `{"station":"npr"}`))
	if calls.Load() != 2 {
		t.Errorf("%d Deepgram connections, want a second one", calls.Load())
	}
}

// A client that has stopped reading must not hold up a shutdown: its session
// is over when EndLive says so, in the middle of a write. 15 s of sound is less
// than the queue holds, or the full queue would end the session first.
func TestEndLiveEndsASessionNobodyReads(t *testing.T) {
	playStation(t, testMP3(t, 15), func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	s := deepgramThat(t, func(conn *websocket.Conn, r *http.Request) {
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	})
	served := make(chan struct{})
	var written atomic.Int64
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		r.Host = "127.0.0.1:8770"
		s.ServeHTTP(countedWriter{w, &written}, r)
	}))
	// A small socket buffer, so that so little sound fills it.
	front.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		c.(*net.TCPConn).SetWriteBuffer(4096)
		return ctx
	}
	front.Start()
	defer front.Close()
	res, err := http.Post(front.URL+"/api/live", "application/json", strings.NewReader(`{"station":"npr"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// Blocked in a write once the socket's buffers are full: nothing more goes.
	for last, still := int64(-1), 0; still < 10; time.Sleep(50 * time.Millisecond) {
		if now := written.Load(); now == last && now > 0 {
			still++
		} else {
			last, still = now, 0
		}
	}
	select {
	case <-served:
		t.Fatal("over before EndLive")
	default:
	}
	s.EndLive()
	select {
	case <-served:
	case <-time.After(3 * time.Second):
		t.Fatal("still running after EndLive")
	}
}

// countedWriter counts what the handler has written. Unwrap keeps the
// deadlines reachable (http.ResponseController).
type countedWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w countedWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.n.Add(int64(n))
	return n, err
}
func (w countedWriter) Flush()                      { w.ResponseWriter.(http.Flusher).Flush() }
func (w countedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
