package server

import (
	"context"
	"errors"
	"hash/maphash"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

type liveStats struct {
	sttBytes, words, radioReconnects, gaps, sttReconnects, sttSwitches atomic.Int64
}

const (
	// No byte for this long: the connection is dead. comart has ~6 s of audio
	// in hand and a reconnect takes ~2 s, so noticing late is a silence.
	liveStall = 1500 * time.Millisecond
	// The frames that must match in a row to join two connections (~0.3 s;
	// one alone could be digital silence, which repeats).
	spliceFrames = 8
	// How far into a new connection to look for the join before calling it a
	// gap: more frames than the burst it starts with.
	spliceSearch = 250

	liveBackoffMax = 8 * time.Second
)

// pullStation copies the station's MP3 frames to w until ctx ends, across
// reconnects. The station's servers send every listener the same encoded
// frames, and a new connection starts with a few seconds already heard, so
// the new one is joined right after the last frame of the old: nothing
// twice, nothing missing. When they do not overlap, it is a gap.
func pullStation(ctx context.Context, url string, w io.Writer, out *liveOut, stats *liveStats) {
	sp := &splicer{seed: maphash.MakeSeed(), out: w}
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: 8 * time.Second}).DialContext,
		ResponseHeaderTimeout: 8 * time.Second, TLSHandshakeTimeout: 8 * time.Second,
	}}
	defer client.CloseIdleConnections()
	up := false
	wait := time.Duration(0)
	for first := true; ctx.Err() == nil; first = false {
		if !first {
			stats.radioReconnects.Add(1)
			sp.reconnected()
		}
		got, err := pullOnce(ctx, client, url, sp, func() {
			if !up {
				up = true
				out.state("radio", true)
			}
		})
		stats.gaps.Store(sp.gaps)
		if errors.Is(err, errDecoderGone) || ctx.Err() != nil {
			return
		}
		if up {
			up = false
			out.state("radio", false)
		}
		if got {
			wait = 0 // it was playing: try again at once
		} else if wait = max(wait*2, 500*time.Millisecond); wait > liveBackoffMax {
			wait = liveBackoffMax
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

var errDecoderGone = errors.New("decoder gone")

func pullOnce(ctx context.Context, client *http.Client, url string, sp *splicer, playing func()) (got bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "ai-service")
	res, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, errors.New(res.Status)
	}
	stall := time.AfterFunc(2*liveStall, cancel)
	defer stall.Stop()
	var parser mp3Parser
	buf := make([]byte, 4096)
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			stall.Reset(liveStall)
			for _, f := range parser.feed(buf[:n]) {
				if err := sp.frame(f); err != nil {
					return got, errDecoderGone
				}
				got = true
				playing()
			}
		}
		if rerr != nil {
			return got, rerr
		}
	}
}

// splicer writes frames on, joining a new connection to the old one.
type splicer struct {
	seed    maphash.Seed
	out     io.Writer
	tail    []uint64 // the last frames written, newest last
	joining bool
	held    [][]byte // a new connection's frames, until the join is found
	hashes  []uint64
	gaps    int64
}

func (s *splicer) reconnected() {
	s.joining = len(s.tail) == spliceFrames
	s.held, s.hashes = nil, nil
}

func (s *splicer) frame(f []byte) error {
	if !s.joining {
		return s.write(f)
	}
	s.held = append(s.held, f)
	s.hashes = append(s.hashes, maphash.Bytes(s.seed, f))
	if n := len(s.hashes); n >= spliceFrames {
		match := true
		for i, h := range s.hashes[n-spliceFrames:] {
			if h != s.tail[i] {
				match = false
				break
			}
		}
		if match {
			s.joining, s.held, s.hashes = false, nil, nil // all of it was heard already
			return nil
		}
	}
	if len(s.held) < spliceSearch {
		return nil
	}
	held := s.held
	s.joining, s.held, s.hashes = false, nil, nil
	s.gaps++
	for _, h := range held {
		if err := s.write(h); err != nil {
			return err
		}
	}
	return nil
}

func (s *splicer) write(f []byte) error {
	s.tail = append(s.tail, maphash.Bytes(s.seed, f))
	if len(s.tail) > spliceFrames {
		s.tail = s.tail[1:]
	}
	_, err := s.out.Write(f)
	return err
}

// mp3Parser cuts a byte stream into whole MPEG audio Layer III frames. It
// starts at the first header that another one follows, so a connection that
// joins mid-frame costs that frame only.
type mp3Parser struct {
	buf    []byte
	synced bool
}

func (p *mp3Parser) feed(b []byte) [][]byte {
	p.buf = append(p.buf, b...)
	var frames [][]byte
	for {
		if len(p.buf) < 4 {
			return frames
		}
		n := mp3FrameLen(p.buf)
		if n == 0 {
			p.synced = false
			p.buf = p.buf[1:]
			continue
		}
		if !p.synced {
			if len(p.buf) < n+4 {
				return frames
			}
			if mp3FrameLen(p.buf[n:]) == 0 {
				p.buf = p.buf[1:]
				continue
			}
			p.synced = true
		}
		if len(p.buf) < n {
			return frames
		}
		frames = append(frames, append([]byte(nil), p.buf[:n]...))
		p.buf = p.buf[n:]
	}
}

var (
	mp3Kbps1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3Kbps2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3Rates = [3]int{44100, 48000, 32000}
)

// mp3FrameLen is the length of the Layer III frame whose header b starts
// with, or 0 when it is not one.
func mp3FrameLen(b []byte) int {
	if len(b) < 4 || b[0] != 0xff || b[1]&0xe0 != 0xe0 || b[1]>>1&3 != 1 {
		return 0
	}
	version, rateIdx := b[1]>>3&3, b[2]>>2&3
	if version == 1 || rateIdx == 3 {
		return 0
	}
	kbps, rate, k := mp3Kbps1[b[2]>>4], mp3Rates[rateIdx], 144
	if version != 3 { // MPEG-2, 2.5
		kbps, rate, k = mp3Kbps2[b[2]>>4], rate/2, 72
		if version == 0 {
			rate /= 2
		}
	}
	if kbps == 0 {
		return 0
	}
	return k*kbps*1000/rate + int(b[2]>>1&1)
}
