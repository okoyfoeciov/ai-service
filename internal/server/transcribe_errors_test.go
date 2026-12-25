package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ai-service/internal/config"
)

// What a failed take says: the provider's own reason, not the ffmpeg that
// broke because of it.

// slowTake is a WAV of silence that arrives as a recording does, a piece at a
// time, for two seconds or so: a provider can answer while it is being sent.
type slowTake struct {
	head []byte
	left int
}

func newSlowTake() *slowTake {
	head := testWAV()[:44]
	binary.LittleEndian.PutUint32(head[4:8], 0xffffffff) // no length yet
	binary.LittleEndian.PutUint32(head[40:44], 0xffffffff)
	return &slowTake{head: head, left: 60}
}

func (s *slowTake) Read(p []byte) (int, error) {
	if len(s.head) > 0 {
		n := copy(p, s.head)
		s.head = s.head[n:]
		return n, nil
	}
	if s.left == 0 {
		return 0, io.EOF
	}
	s.left--
	time.Sleep(30 * time.Millisecond)
	n := min(len(p), 3200)
	clear(p[:n])
	return n, nil
}

func postTake(t *testing.T, s *Server, take io.Reader) (int, string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/transcribe/stream", take)
	req.Host = "127.0.0.1:8770"
	req.Header.Set("Content-Type", "audio/wav")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func assemblyAIServer(t *testing.T, url string, hc *http.Client) *Server {
	t.Helper()
	old := assemblyAILiveURL
	assemblyAILiveURL = url
	t.Cleanup(func() { assemblyAILiveURL = old })
	return &Server{cfg: config.Config{AssemblyAIKey: "k", TranscribeProvider: config.ProviderAssemblyAI}, httpShort: hc}
}

func wants(t *testing.T, code int, body string, parts ...string) {
	t.Helper()
	if code != http.StatusBadGateway {
		t.Errorf("status %d", code)
	}
	for _, want := range parts {
		if !strings.Contains(body, want) {
			t.Errorf("answer %s has no %s", body, want)
		}
	}
}

func TestAssemblyAIRefusalDuringTheTakeOverHTTP2(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":"rate limited"}`)
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	defer up.Close()
	code, body := postTake(t, assemblyAIServer(t, up.URL, up.Client()), newSlowTake())
	wants(t, code, body, `"assemblyai returned 429"`, `"assemblyAIStatus":429`, `"retryAfter":"7"`, "rate limited")
}

func TestAssemblyAIRefusalDuringTheTakeOverHTTP1(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		for r := bufio.NewReader(conn); ; {
			if line, err := r.ReadString('\n'); err != nil || line == "\r\n" {
				break
			}
		}
		const refusal = `{"error":"bad key"}`
		fmt.Fprintf(conn, "HTTP/1.1 401 Unauthorized\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(refusal), refusal)
		time.Sleep(200 * time.Millisecond)
	}()
	code, body := postTake(t, assemblyAIServer(t, "http://"+ln.Addr().String(), &http.Client{}), newSlowTake())
	wants(t, code, body, `"assemblyai returned 401"`, "bad key")
}

// A recording ffmpeg cannot read is not an AssemblyAI that cannot be reached.
func TestAssemblyAIUndecodableTake(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	code, body := postTake(t, assemblyAIServer(t, up.URL, up.Client()), strings.NewReader(strings.Repeat("not audio at all ", 200)))
	wants(t, code, body, "could not stream the recording to AssemblyAI", "ffmpeg")

	up.Close()
	code, body = postTake(t, assemblyAIServer(t, up.URL, &http.Client{}), bytes.NewReader(testWAV()))
	wants(t, code, body, "could not reach AssemblyAI")
}

// deepgramThat points the live URL at a WebSocket server that runs handle for
// each connection, then drops it.
func deepgramThat(t *testing.T, handle func(conn *websocket.Conn, r *http.Request)) *Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		handle(conn, r)
	}))
	t.Cleanup(up.Close)
	old := deepgramLiveURL
	deepgramLiveURL = "ws" + strings.TrimPrefix(up.URL, "http")
	t.Cleanup(func() { deepgramLiveURL = old })
	return &Server{cfg: config.Config{DeepgramAPIKey: "k",
		TranscribeProvider: config.ProviderDeepgram, LiveProvider: config.ProviderDeepgram}}
}

func TestDeepgramClosesDuringTheTake(t *testing.T) {
	s := deepgramThat(t, func(conn *websocket.Conn, r *http.Request) {
		conn.Read(r.Context())
		conn.Close(websocket.StatusInternalError, "NET-0001 no audio")
	})
	code, body := postTake(t, s, newSlowTake())
	wants(t, code, body, "could not stream the recording to Deepgram", "NET-0001 no audio")
}

// A connection that drops before Deepgram's last words must not pass for a
// whole transcript; a normal close is one, with or without Metadata.
func TestDeepgramEndsBeforeMetadata(t *testing.T) {
	for _, normal := range []bool{false, true} {
		s := deepgramThat(t, func(conn *websocket.Conn, r *http.Request) {
			for {
				typ, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				if typ == websocket.MessageText && strings.Contains(string(data), "CloseStream") {
					conn.Write(r.Context(), websocket.MessageText, []byte(dgFirst))
					if normal {
						conn.Close(websocket.StatusNormalClosure, "")
					}
					return
				}
			}
		})
		code, body := postTake(t, s, bytes.NewReader(testWAV()))
		if normal {
			if code != http.StatusOK || !strings.Contains(body, "Quokkas eat marmalade.") {
				t.Errorf("a normal close: %d %s", code, body)
			}
			continue
		}
		wants(t, code, body, "deepgram closed before the end of the transcript")
	}
}
