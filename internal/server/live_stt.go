package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"ai-service/internal/config"
)

// pcmRing is the recognizer's audio, addressed by byte offset from the first
// sample of the session, so a new connection can replay what the last one
// had not answered for.
type pcmRing struct {
	mu    sync.Mutex
	buf   []byte
	end   int64
	fresh chan struct{} // closed and replaced on every write
}

func newPCMRing(size int) *pcmRing {
	return &pcmRing{buf: make([]byte, size), fresh: make(chan struct{})}
}

func (r *pcmRing) write(b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(b) > 0 {
		n := copy(r.buf[r.end%int64(len(r.buf)):], b)
		r.end += int64(n)
		b = b[n:]
	}
	close(r.fresh)
	r.fresh = make(chan struct{})
}

// size is how much audio the session has had: the offset the next write goes to.
func (r *pcmRing) size() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.end
}

// read waits for audio at pos and returns up to limit bytes of it, with the
// offset they start at: later than pos only when pos has left the ring.
func (r *pcmRing) read(ctx context.Context, pos int64, limit int) (int64, []byte, error) {
	for {
		r.mu.Lock()
		size := int64(len(r.buf))
		pos = max(pos, r.end-size)
		if n := min(r.end-pos, int64(limit), size-pos%size); n > 0 {
			b := append([]byte(nil), r.buf[pos%size:pos%size+n]...)
			r.mu.Unlock()
			return pos, b, nil
		}
		fresh := r.fresh
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return pos, nil, ctx.Err()
		case <-fresh:
		}
	}
}

// liveSTT is one connection to a live recognizer: it sends the ring from
// offset `from` until ctx or the connection ends, and says what it hears.
// Another provider is another one of these.
type liveSTT func(ctx context.Context, ring *pcmRing, from int64, stats *liveStats, say liveSay) error

// liveSay is where a recognizer's words go, with times in milliseconds of the
// session's clock.
type liveSay struct {
	// final: every span the recognizer will not revise, in order.
	final func(endMS int64, words []liveWord)
	// interim: all it has heard since the last final span, so far, from the
	// sound up to toMS. Each one replaces the one before.
	interim func(toMS int64, words []liveWord)
	// private: the sound is the owner's, not a public station's. It must not
	// be kept to train on, where the provider takes that per request.
	private bool
}

// liveHow is what differs between the sources.
type liveHow struct {
	from int64 // where in the ring to start
	// now: words are read as they are said (the PC's sound), so interim words
	// go out too, and a new connection replays liveReplay at most. The radio
	// is heard late, and wants every word instead.
	now bool
}

// liveReplay: how far back a new connection starts when captions must be of
// now. More would only show words long gone.
const liveReplay = 5 * liveSTTBPS

// runLiveSTT keeps a recognizer connected. A new connection starts where the
// last final span ended, so no word is lost and none comes twice; so does
// the one after a tray pick, on the provider picked.
func (s *Server) runLiveSTT(ctx context.Context, out *liveOut, ring *pcmRing, stats *liveStats, how liveHow) {
	done := how.from * 1000 / liveSTTBPS
	up, switched := false, false
	pending := ""     // the interim words the client has, as they were sent
	reach := int64(0) // the middle of the last of them
	send := func(t string, to int64, words []liveWord) {
		out.event(map[string]any{"t": t, "to": to, "words": words})
	}
	fresh := func(words []liveWord) []liveWord {
		kept := words[:0]
		for _, w := range words {
			if w.EndMS > done { // a replay's words at the seam
				kept = append(kept, w)
			}
		}
		return kept
	}
	working := func() {
		if !up {
			up = true
			if out.sttLost {
				out.sttLost = false
				out.state("stt", true)
			}
		}
	}
	wait := time.Duration(0)
	for first := true; ctx.Err() == nil; first = false {
		if switched {
			stats.sttSwitches.Add(1)
		} else if !first {
			stats.sttReconnects.Add(1)
		}
		select { // answered by the line below
		case <-out.repick:
		default:
		}
		name := s.LiveProvider()
		var provider liveSTT = s.liveDeepgram
		if name == config.ProviderAssemblyAI {
			provider = s.liveAssemblyAI
		}
		conn, hangUp := context.WithCancel(ctx)
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			for {
				select {
				case <-conn.Done():
					return
				case <-out.repick:
					if s.LiveProvider() != name {
						hangUp()
						return
					}
				}
			}
		}()
		if how.now {
			done = max(done, (ring.size()-liveReplay)*1000/liveSTTBPS)
		}
		from := done * liveSTTBPS / 1000 &^ 1
		say := liveSay{private: how.now, interim: func(int64, []liveWord) {}}
		say.final = func(endMS int64, words []liveWord) {
			wait = 0
			working()
			words = fresh(words)
			done = max(done, endMS)
			if len(words) > 0 || pending != "" {
				stats.words.Add(int64(len(words)))
				send("words", endMS, words)
			}
			if pending != "" && reach >= endMS {
				// The client still shows a word past this span. Whatever comes
				// next settles it, "nothing" too, so that is sent as well.
				pending = "?"
			} else {
				pending = ""
			}
		}
		if how.now {
			say.interim = func(toMS int64, words []liveWord) {
				working()
				words = fresh(words)
				said := ""
				for _, w := range words {
					said += w.Text + " "
				}
				if said != pending {
					pending, reach = said, 0
					if n := len(words); n > 0 {
						reach = (words[n-1].StartMS + words[n-1].EndMS) / 2
					}
					send("interim", toMS, words)
				}
			}
		}
		_ = provider(conn, ring, from, stats, say)
		hangUp()
		<-watched
		if ctx.Err() != nil {
			return
		}
		if switched = s.LiveProvider() != name; switched {
			wait = 0
			continue // not a loss: nobody is told
		}
		if up || !out.sttLost {
			up, out.sttLost = false, true
			out.state("stt", false)
		}
		select {
		case <-ctx.Done():
		case <-out.repick:
		case <-time.After(wait):
		}
		wait = min(max(wait*2, 500*time.Millisecond), 10*time.Second)
	}
}

type deepgramLiveMessage struct {
	Type     string  `json:"type"`
	IsFinal  bool    `json:"is_final"`
	Start    float64 `json:"start"`
	Duration float64 `json:"duration"`
	Channel  struct {
		Alternatives []struct {
			Words []struct {
				Word           string  `json:"word"`
				PunctuatedWord string  `json:"punctuated_word"`
				Start          float64 `json:"start"`
				End            float64 `json:"end"`
			} `json:"words"`
		} `json:"alternatives"`
	} `json:"channel"`
}

// Nothing from Deepgram for liveDead: the line is dead and never said so. It
// answers about every second while sound flows, but never a KeepAlive, and a
// dead line takes those too. So a KeepAlive only puts the verdict off, and the
// first sound after a silence must be answered within liveAnswer.
var (
	liveDead      = 30 * time.Second
	liveKeepAlive = 4 * time.Second
	liveAnswer    = 5 * time.Second
)

// liveDeepgram: Nova-3, final and interim results. Measured on 10 minutes of NPR
// (2026-12-22, 1,261 words): Deepgram closes a span at least every ~5 s even
// when nobody pauses, and with endpointing=10 every word was final within
// 5.8 s of being spoken (p95 5.1 s; 300 is slower), which is why comart plays
// 6 s behind. interim_results stays on for the radio too, which drops them:
// spans close on time only with it, and it is what the measurement used.
func (s *Server) liveDeepgram(ctx context.Context, ring *pcmRing, from int64, stats *liveStats, say liveSay) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	q := url.Values{
		"model": {deepgramModel}, "language": {deepgramLanguage},
		"smart_format": {"true"}, "punctuate": {"true"},
		"encoding": {"linear16"}, "sample_rate": {strconv.Itoa(streamSampleRate)}, "channels": {strconv.Itoa(streamChannels)},
		"interim_results": {"true"}, "endpointing": {"10"},
	}
	if say.private {
		q.Set("mip_opt_out", "true")
	}
	// Wait for audio first: Deepgram closes a connection that sends none.
	pos, chunk, err := ring.read(ctx, from, liveSTTBPS/10)
	if err != nil {
		return err
	}
	base := pos * 1000 / liveSTTBPS
	dialCtx, dialDone := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, deepgramLiveURL+"?"+q.Encode(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Token " + s.cfg.DeepgramAPIKey}},
	})
	dialDone()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	dead := time.AfterFunc(liveDead, cancel)
	defer dead.Stop()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer cancel()
		for {
			if conn.Write(ctx, websocket.MessageBinary, chunk) != nil {
				return
			}
			stats.sttBytes.Add(int64(len(chunk)))
			pos += int64(len(chunk))
			waited := false
			for {
				// The station is silent (a reconnect): keep the line open.
				quiet, stop := context.WithTimeout(ctx, liveKeepAlive)
				at, next, err := ring.read(quiet, pos, liveSTTBPS/10)
				stop()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					if conn.Write(ctx, websocket.MessageText, []byte(`{"type":"KeepAlive"}`)) != nil {
						return
					}
					dead.Reset(liveDead)
					waited = true
					continue
				}
				if at != pos {
					return // it fell out of the ring: reconnect, or the clock would be off
				}
				if waited {
					dead.Reset(liveAnswer)
				}
				chunk = next
				break
			}
		}
	}()
	defer func() { cancel(); <-sent }()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		dead.Reset(liveDead)
		var m deepgramLiveMessage
		if typ != websocket.MessageText || json.Unmarshal(data, &m) != nil ||
			m.Type != "Results" || len(m.Channel.Alternatives) == 0 {
			continue
		}
		words := make([]liveWord, 0, len(m.Channel.Alternatives[0].Words))
		for _, w := range m.Channel.Alternatives[0].Words {
			text := w.PunctuatedWord
			if text == "" {
				text = w.Word
			}
			if text != "" {
				words = append(words, liveWord{text, base + int64(w.Start*1000), base + int64(w.End*1000)})
			}
		}
		if to := base + int64((m.Start+m.Duration)*1000); m.IsFinal {
			say.final(to, words)
		} else {
			say.interim(to, words)
		}
	}
}
