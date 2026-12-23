package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
)

// POST /api/live: live captions for comart. Two sources, told apart by the
// Content-Type: a radio station (application/json, here) and the PC's own
// sound, which comart uploads (audio/pcm, live_pc.go).
//
// The radio. One connection to the
// station, one decode, two uses of the same samples: 48 kHz stereo for the
// client to play, 16 kHz mono for the live recognizer. Both start at the same
// first sample, so ONE clock (milliseconds from it) times the audio and every
// word, and the client can play the audio late and show each word as it is
// heard.
//
// It is billed (the recognizer, per second of audio), so it is a POST that
// must say application/json or audio/pcm, like the other billed routes: a web
// page cannot send those without a preflight, which nothing here answers.
// Never a GET.
//
// The answer never ends by itself while the station plays. It is frames of
// [1 byte type][4 bytes length, big endian][payload]:
//
//	1  PCM, s16le stereo 48 kHz, contiguous from sample 0
//	2  JSON: {"t":"words","to","words":[{"w","s","e"}]}  final words, in
//	         order, never revised (s, e: ms), for the sound up to "to"
//	         {"t":"interim","to","words":[…]} the PC's sound only: all that
//	         is said after the last final word, as heard so far. The next
//	         "interim" replaces it, and "words" the part of it up to its "to".
//	         {"t":"radio","ok":bool} the station's connection, on a change
//	         {"t":"stt","ok":bool}   the recognizer's, on a change
//
// The client hanging up stops everything, the billing included. Words are
// never logged.
const (
	livePCM  = 1
	liveJSON = 2

	livePlayRate = 48000
	livePlayBPS  = livePlayRate * 2 * 2 // bytes a second
	liveSTTBPS   = streamSampleRate * 2

	// The recognizer starts this far into the audio. A station sends a burst
	// on connect (NPR: ~6.4 s) and comart plays 6 s behind, so what is before
	// this point is heard at once: its captions could only come late.
	liveSTTStart = 6 * liveSTTBPS
	// What a new recognizer connection can replay.
	liveRingBytes = 120 * liveSTTBPS
	// Frames waiting for a client that reads too slowly (~20 s), then it is cut.
	liveQueue = 512
)

var liveStations = map[string]string{
	"npr": "https://npr-ice.streamguys1.com/live.mp3",
}

type liveWord struct {
	Text    string `json:"w"`
	StartMS int64  `json:"s"`
	EndMS   int64  `json:"e"`
}

type liveFrame struct {
	kind byte
	data []byte
}

// liveOut is the queue to the client. A full one means the client stopped
// reading: the session ends rather than grow without bound.
type liveOut struct {
	ch     chan liveFrame
	cancel context.CancelFunc
	// repick is poked when the tray picks another recognizer.
	repick chan struct{}
	// sttLost: the client was told the recognizer is gone. runLiveSTT's, and
	// runPC's once that has returned.
	sttLost bool
}

func (o *liveOut) send(kind byte, data []byte) {
	select {
	case o.ch <- liveFrame{kind, data}:
	default:
		o.cancel()
	}
}

func (o *liveOut) event(v any) {
	if b, err := json.Marshal(v); err == nil {
		o.send(liveJSON, b)
	}
}

func (o *liveOut) state(what string, ok bool) {
	o.event(map[string]any{"t": what, "ok": ok})
}

// LiveProviders returns the recognizers /api/live can use, in the order the
// tray menu shows them. The slice is a copy.
func (s *Server) LiveProviders() []string {
	return append([]string(nil), s.liveProviders...)
}

// LiveProvider returns the recognizer /api/live is using now.
func (s *Server) LiveProvider() string {
	if v, ok := s.liveProvider.Load().(string); ok && v != "" {
		return v
	}
	return s.cfg.LiveProvider // a Server built by hand in a test
}

// SetLiveProvider switches /api/live to provider, the sessions already
// playing included: the radio goes on and the new recognizer starts at the
// last settled word. It reports false for a provider that is not configured.
func (s *Server) SetLiveProvider(provider string) bool {
	for _, enabled := range s.liveProviders {
		if provider != enabled {
			continue
		}
		s.liveProvider.Store(provider)
		s.liveMu.Lock()
		defer s.liveMu.Unlock()
		for out := range s.liveOpen {
			select {
			case out.repick <- struct{}{}:
			default:
			}
		}
		return true
	}
	return false
}

// EndLive ends every live session. A radio never ends by itself, so without
// this a graceful shutdown would wait its whole budget for one.
func (s *Server) EndLive() {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	s.liveClosed = true
	for out := range s.liveOpen {
		out.cancel()
	}
}

// openLive registers a session, unless the server is shutting down.
func (s *Server) openLive(out *liveOut) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveClosed {
		return false
	}
	if s.liveOpen == nil {
		s.liveOpen = map[*liveOut]struct{}{}
	}
	s.liveOpen[out] = struct{}{}
	return true
}

func (s *Server) closeLive(out *liveOut) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	delete(s.liveOpen, out)
}

func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	pc := false
	if !requireType(w, r, "application/json or "+livePCType, func(mt string) bool {
		pc = mt == livePCType
		return pc || isJSON(mt)
	}) {
		return
	}
	source, station := "pc", ""
	control := http.NewResponseController(w)
	if pc {
		// Read the upload while the answer is being written, a refusal too:
		// without it Go throws the upload away first.
		if err := control.EnableFullDuplex(); err != nil {
			jsonError(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		// What is left of an upload, or its read deadline, must not meet the
		// next request.
		w.Header().Set("Connection", "close")
	} else {
		var req struct {
			Station string `json:"station"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
			jsonError(w, "bad request", http.StatusBadRequest)
			return
		}
		url, ok := liveStations[req.Station]
		if !ok {
			jsonError(w, "unknown station", http.StatusBadRequest)
			return
		}
		source, station = req.Station, url
	}
	if s.LiveProvider() == "" {
		jsonError(w, "live captions need DEEPGRAM_API_KEY or ASSEMBLYAI_API_KEY", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		jsonError(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if pc {
		// A read waiting for sound does not end with ctx.
		defer context.AfterFunc(ctx, func() { control.SetReadDeadline(time.Now()) })()
	}
	out := &liveOut{ch: make(chan liveFrame, liveQueue), cancel: cancel, repick: make(chan struct{}, 1)}
	if !s.openLive(out) {
		jsonError(w, "shutting down", http.StatusInternalServerError)
		return
	}
	defer s.closeLive(out)
	ring := newPCMRing(liveRingBytes)
	started := time.Now()
	var stats liveStats
	var wg sync.WaitGroup
	if pc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			s.runPC(ctx, r.Body, out, ring, &stats)
		}()
	} else {
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer cancel()
			if err := runRadio(ctx, station, out, ring, &stats); err != nil && ctx.Err() == nil {
				log.Printf("live: decoder: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			s.runLiveSTT(ctx, out, ring, &stats, liveHow{from: liveSTTStart})
		}()
	}

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	var head [5]byte
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case f := <-out.ch:
			head[0] = f.kind
			binary.BigEndian.PutUint32(head[1:], uint32(len(f.data)))
			_, err := w.Write(head[:])
			if err == nil {
				_, err = w.Write(f.data)
			}
			if err != nil {
				cancel()
				break
			}
			if len(out.ch) == 0 {
				flusher.Flush()
			}
		}
	}
	cancel()
	wg.Wait()
	log.Printf("live: source=%s provider=%s duration=%s stt_audio=%ds words=%d radio_reconnects=%d gaps=%d stt_reconnects=%d stt_switches=%d",
		source, s.LiveProvider(), time.Since(started).Round(time.Second), stats.sttBytes.Load()/liveSTTBPS,
		stats.words.Load(), stats.radioReconnects.Load(), stats.gaps.Load(), stats.sttReconnects.Load(), stats.sttSwitches.Load())
}

// runRadio keeps one ffmpeg fed for the whole session, whatever happens to
// the connections, and hands its two outputs on.
func runRadio(ctx context.Context, station string, out *liveOut, ring *pcmRing, stats *liveStats) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r16, w16, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r16.Close()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error",
		"-probesize", "32", "-analyzeduration", "0", "-fflags", "nobuffer", "-f", "mp3", "-i", "pipe:0",
		"-map", "0:a", "-ac", "2", "-ar", "48000", "-f", "s16le", "-flush_packets", "1", "pipe:1",
		"-map", "0:a", "-ac", "1", "-ar", "16000", "-f", "s16le", "-flush_packets", "1", "pipe:3")
	cmd.ExtraFiles = []*os.File{w16}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		w16.Close()
		return err
	}
	play, err := cmd.StdoutPipe()
	if err != nil {
		w16.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		w16.Close()
		return err
	}
	w16.Close() // ffmpeg has its own copy

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer stdin.Close()
		pullStation(ctx, station, stdin, out, stats)
	}()
	go func() {
		defer wg.Done()
		defer cancel()
		// 40 ms at a time, always whole sample pairs.
		for {
			buf := make([]byte, livePlayBPS/25)
			if _, err := io.ReadFull(play, buf); err != nil {
				return
			}
			out.send(livePCM, buf)
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, liveSTTBPS/20)
		for {
			if _, err := io.ReadFull(r16, buf); err != nil {
				return
			}
			ring.write(buf)
		}
	}()
	wg.Wait()
	err = cmd.Wait()
	if err == nil {
		err = errors.New("ffmpeg ended")
	}
	return err
}
