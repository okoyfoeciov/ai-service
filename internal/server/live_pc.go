package server

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"time"
)

// The PC's sound: what the owner is watching, captioned as it is heard.
// comart captures it and uploads it for as long as the captions are on, as raw
// s16le mono 16 kHz; the answer is the same frames as the radio's, words only.
// The sound is heard at once, so nothing can wait for final words (they come
// up to ~6 s late): interim ones go out as they come, and are corrected.
const livePCType = "audio/pcm"

// liveIdle: after this much silence the recognizer is hung up, and nothing is
// sent or billed until there is sound again. Longer than any span takes to
// settle, so no word is cut off.
const liveIdle = 20 * liveSTTBPS

// livePCStall: comart uploads silence too, so an upload with nothing in it for
// this long has a broken capture behind it. The recognizer is hung up then as
// well: AssemblyAI bills for the time it is open.
var livePCStall = 5 * time.Second

// silent: a paused player, or nothing playing, is digital silence or close to
// it (-60 dBFS).
func silent(pcm []byte) bool {
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm[i:])); v > 32 || v < -32 {
			return false
		}
	}
	return true
}

// runPC takes the upload until it ends. The body must always be being read:
// that is how the client's hanging up is noticed.
//
// The session's clock counts the sound sent on, not the time gone by: a long
// silence is ~20 s of it.
func (s *Server) runPC(ctx context.Context, body io.Reader, out *liveOut, ring *pcmRing, stats *liveStats) {
	var call context.Context // the recognizer's; nil: there is none
	var cancel context.CancelFunc
	var stall *time.Timer
	var wg sync.WaitGroup
	hangUp := func() {
		if call == nil {
			return
		}
		stall.Stop()
		cancel()
		wg.Wait()
		call = nil
		if out.sttLost { // no longer wanted is not lost
			out.sttLost = false
			out.state("stt", true)
		}
	}
	defer hangUp()
	quiet := 0
	buf := make([]byte, liveSTTBPS/20)
	for {
		if _, err := io.ReadFull(body, buf); err != nil {
			return
		}
		if call != nil {
			stall.Reset(livePCStall)
			if call.Err() != nil {
				hangUp()
			}
		}
		if silent(buf) {
			quiet += len(buf)
		} else {
			quiet = 0
		}
		if call == nil {
			if quiet > 0 {
				continue
			}
			call, cancel = context.WithCancel(ctx)
			stall = time.AfterFunc(livePCStall, cancel)
			how := liveHow{from: ring.size(), now: true}
			wg.Add(1)
			go func(call context.Context) {
				defer wg.Done()
				s.runLiveSTT(call, out, ring, stats, how)
			}(call)
		}
		ring.write(buf)
		if quiet >= liveIdle {
			hangUp()
		}
	}
}
