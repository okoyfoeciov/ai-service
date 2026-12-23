package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// AssemblyAI's streaming API, for the live captions. Not the recordings' API in
// assemblyai.go: another host, another protocol, another model.
var assemblyAIStreamURL = "wss://streaming.assemblyai.com/v3/ws"

const assemblyAIStreamModel = "assemblyai-stt-3-7-realtime-agent"

// aaiChunk is what one message carries: AssemblyAI closes a session that is
// sent less than 20 ms at a time (or more than 1 s).
const aaiChunk = liveSTTBPS / 20

type aaiWord struct {
	Text  string `json:"text"`
	Start int64  `json:"start"` // ms of this connection's audio
	End   int64  `json:"end"`
}

type aaiMessage struct {
	Type      string    `json:"type"`
	TurnOrder int       `json:"turn_order"`
	EndOfTurn bool      `json:"end_of_turn"`
	Words     []aaiWord `json:"words"`
}

// turnCutter says when to close a turn. In manual mode AssemblyAI settles
// words only when told to, and radio does not pause, so: at the first quiet
// 100 ms once a turn is 3 s old, and at 5 s wherever it is. The recordings
// this was measured on: 10 minutes of NPR, every word final within 5.5 s.
type turnCutter struct {
	levels [100]int64 // mean square of the last 5 s, 50 ms each
	n      int
	age    int // chunks in this turn
}

func (c *turnCutter) feed(pcm []byte) bool {
	var sum int64
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int64(int16(binary.LittleEndian.Uint16(pcm[i:])))
		sum += v * v
	}
	c.levels[c.n%len(c.levels)] = sum / int64(max(len(pcm)/2, 1))
	c.n++
	c.age++
	if c.age < 60 {
		return false
	}
	if c.age < 100 {
		sorted := slices.Clone(c.levels[:min(c.n, len(c.levels))])
		slices.Sort(sorted)
		quiet := sorted[len(sorted)/2] / 4 // half the median level
		for back := 1; back <= 2; back++ {
			if c.levels[(c.n-back)%len(c.levels)] >= quiet {
				return false
			}
		}
	}
	c.age = 0
	return true
}

// restoreLost puts back what a turn's final dropped. On NPR (2026-12-22) this
// model twice returned a final without words its own partials had just had:
// once an empty one, once one missing its first words. A single word before an
// empty final was the tail of the turn before, so that stays dropped.
func restoreLost(partial, final []aaiWord) []aaiWord {
	if len(final) == 0 {
		if len(partial) < 2 {
			return nil
		}
		return partial
	}
	key := func(w aaiWord) string { return strings.ToLower(strings.Trim(w.Text, `.,?!;:"'“”‘’—-`)) }
	if len(final) < 2 || len(partial) < 3 || key(partial[0]) == key(final[0]) {
		return final
	}
	for i := 1; i+1 < len(partial); i++ {
		if key(partial[i]) != key(final[0]) || key(partial[i+1]) != key(final[1]) {
			continue
		}
		out := append(slices.Clone(partial[:i]), final...)
		for j := i; j < len(out); j++ { // the final had given their time to its own first word
			out[j].Start = max(out[j].Start, out[i-1].End)
			out[j].End = max(out[j].End, out[j].Start)
		}
		return out
	}
	return final
}

// readFull waits for exactly size bytes at pos: ring.read returns what there
// is. The offset it returns is later than pos when pos has left the ring.
func (r *pcmRing) readFull(ctx context.Context, pos int64, size int) (int64, []byte, error) {
	at, b, err := r.read(ctx, pos, size)
	for err == nil && len(b) < size {
		var more []byte
		var next int64
		next, more, err = r.read(ctx, at+int64(len(b)), size-len(b))
		if next != at+int64(len(b)) {
			at, b = next, nil
		}
		b = append(b, more...)
	}
	return at, b, err
}

// liveAssemblyAI: AssemblyAI 3.7 Realtime-Agent in manual mode, turns closed
// by turnCutter. Billed for the time the session is OPEN, so every way out
// ends it with Terminate: a socket that only drops can go on being billed.
func (s *Server) liveAssemblyAI(ctx context.Context, ring *pcmRing, from int64, stats *liveStats, say liveSay) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pos, chunk, err := ring.readFull(ctx, from, aaiChunk)
	if err != nil {
		return err
	}
	start := pos
	q := url.Values{
		"speech_model": {assemblyAIStreamModel}, "mode": {"manual"}, "session_heartbeat": {"true"},
		"encoding": {"pcm_s16le"}, "sample_rate": {strconv.Itoa(streamSampleRate)},
	}
	dialCtx, dialDone := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, assemblyAIStreamURL+"?"+q.Encode(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {s.cfg.AssemblyAIKey}},
	})
	dialDone()
	if err != nil {
		return err
	}
	conn.SetReadLimit(1 << 20)

	// The connection outlives ctx by the goodbye. Cancelling a read or a
	// write closes the socket, so neither may use ctx.
	line := context.WithoutCancel(ctx)
	turns := make(chan aaiMessage)
	lost := make(chan error, 1)
	go func() {
		defer conn.CloseNow()
		for {
			// A dead line that never says so: there is a heartbeat every 5 s.
			readCtx, stop := context.WithTimeout(line, 30*time.Second)
			typ, data, err := conn.Read(readCtx)
			stop()
			if err != nil {
				lost <- err
				return
			}
			var m aaiMessage
			if typ != websocket.MessageText || json.Unmarshal(data, &m) != nil || m.Type != "Turn" {
				continue
			}
			select {
			case turns <- m:
			case <-ctx.Done():
			}
		}
	}()

	var mu sync.Mutex
	var cuts []int64 // where each ForceEndpoint not yet answered was sent
	write := func(typ websocket.MessageType, b []byte) error {
		writeCtx, stop := context.WithTimeout(line, 5*time.Second)
		defer stop()
		return conn.Write(writeCtx, typ, b)
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer cancel()
		defer func() {
			if write(websocket.MessageText, []byte(`{"type":"Terminate"}`)) != nil {
				conn.CloseNow()
				return
			}
			time.AfterFunc(3*time.Second, func() { conn.CloseNow() })
		}()
		var cutter turnCutter
		for {
			if write(websocket.MessageBinary, chunk) != nil {
				return
			}
			stats.sttBytes.Add(int64(len(chunk)))
			pos += int64(len(chunk))
			if cutter.feed(chunk) {
				mu.Lock()
				cuts = append(cuts, pos)
				mu.Unlock()
				if write(websocket.MessageText, []byte(`{"type":"ForceEndpoint"}`)) != nil {
					return
				}
			}
			at, next, err := ring.readFull(ctx, pos, aaiChunk)
			if err != nil || at != pos {
				return // the end, or it fell out of the ring: reconnect, or the clock would be off
			}
			chunk = next
		}
	}()
	defer func() { cancel(); <-sent }()

	ms := func(pos int64) int64 { return pos * 1000 / liveSTTBPS }
	timed := func(got []aaiWord) []liveWord {
		words := make([]liveWord, 0, len(got))
		for _, w := range got {
			if w.Text != "" {
				words = append(words, liveWord{w.Text, ms(start) + w.Start, ms(start) + w.End})
			}
		}
		return words
	}
	var partial aaiMessage
	for {
		var m aaiMessage
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-lost:
			return err
		case m = <-turns:
		}
		if !m.EndOfTurn {
			partial = m
			if words := timed(m.Words); len(words) > 0 {
				say.interim(words[len(words)-1].EndMS, words)
			}
			continue
		}
		if partial.TurnOrder != m.TurnOrder {
			partial.Words = nil
		}
		got := restoreLost(partial.Words, m.Words)
		partial = aaiMessage{}
		words := timed(got)
		var end int64
		for _, w := range words {
			end = max(end, w.EndMS)
		}
		mu.Lock()
		if len(cuts) > 0 { // one final for each
			end = ms(cuts[0])
			cuts = cuts[1:]
		}
		mu.Unlock()
		say.final(end, words)
	}
}
