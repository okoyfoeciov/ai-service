// Package llm streams a model's answer, calling onText for every fragment as it
// arrives. It has three clients. Client runs OpenRouter's chat completions, for
// /api/explain and /api/paraphrase (GPT-6.2 Sol) and /api/memoir/check (GPT-6.1
// Terra). Responses
// (responses.go) runs OpenRouter's Responses API, for /api/ask, because only
// that stream reports server-side searches as they run. Claude (claude.go) runs
// the Messages API, for any route.
//
// Chat completions arrive as SSE `data:` lines holding chunk objects,
// `: comment` keep-alives, and `data: [DONE]` at the end. The request fields
// that differ between routes (the token budget, reasoning and provider routing)
// come in as Config.Params rather than being hard-coded here.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Config says where one Client sends its requests.
type Config struct {
	Provider string // name for logs and error messages ("OpenRouter")
	URL      string // the endpoint: chat completions, or Responses for NewResponses
	APIKey   string
	Model    string
	// Params are extra request fields: the provider's own names for the token
	// budget and the reasoning settings (see server.New). They must not set
	// model, messages or stream.
	Params map[string]any
}

// Result is how a completion ended. Code is a short machine tag
// ("http-503", "empty-stream", …); Message, when set, is fit to show a user.
type Result struct {
	OK      bool
	Code    string
	Message string
}

// UserMessage is Message, or a generic provider error naming Code when the
// provider gave no message fit for a user.
func (r Result) UserMessage() string {
	if r.Message != "" {
		return r.Message
	}
	return "Provider error (" + r.Code + ")."
}

// Streamer is what every route but /api/ask needs from a model client:
// Client and Claude both satisfy it.
type Streamer interface {
	Stream(ctx context.Context, prompt string, onText func(string)) Result
}

// PartsStreamer is a Streamer that can take a prompt in two parts: static, the
// same on every request, and dynamic, this request. The model reads
// static + dynamic as one text either way; the split only lets a client mark
// the static part for prompt caching.
type PartsStreamer interface {
	StreamParts(ctx context.Context, static, dynamic string, onText func(string)) Result
}

type Client struct {
	cfg  Config
	http *http.Client
}

// New builds a Client. hc should have no overall timeout: an answer can stream
// for minutes, and the request context is what cancels it.
func New(cfg Config, hc *http.Client) *Client {
	return &Client{cfg: cfg, http: hc}
}

// retryDelays are the waits before each retry of a request that failed with a
// busy or broken upstream (429, 5xx) before any text arrived. A longer
// Retry-After than the wait is honoured up to maxRetryAfter; past that the
// quota will not be back in time, so the request fails at once.
var retryDelays = []time.Duration{time.Second, 2 * time.Second}

const maxRetryAfter = 5 * time.Second

// Stream sends prompt as one user message and calls onText for each fragment
// of the answer. Reasoning fragments are dropped: callers want the answer only.
func (c *Client) Stream(ctx context.Context, prompt string, onText func(string)) Result {
	return c.streamMessages(ctx, []map[string]string{{"role": "user", "content": prompt}}, onText)
}

// StreamParts is Stream for a prompt split into a static and a dynamic part.
// The user message carries two text blocks, and the static one is marked
// cache_control "ephemeral", so the provider keeps it for the next request. Sol
// reuses the shared prefix only when it is marked (measured on GPT-6.1 Sol).
func (c *Client) StreamParts(ctx context.Context, static, dynamic string, onText func(string)) Result {
	content := []map[string]any{
		{"type": "text", "text": static, "cache_control": map[string]any{"type": "ephemeral"}},
		{"type": "text", "text": dynamic},
	}
	return c.streamMessages(ctx, []map[string]any{{"role": "user", "content": content}}, onText)
}

// streamMessages sends one streaming chat request with these messages and
// reads the answer.
func (c *Client) streamMessages(ctx context.Context, messages any, onText func(string)) Result {
	body := map[string]any{}
	for k, v := range c.cfg.Params {
		body[k] = v
	}
	body["model"] = c.cfg.Model
	body["messages"] = messages
	body["stream"] = true
	payload, err := json.Marshal(body)
	if err != nil {
		return Result{Code: "encode", Message: err.Error()}
	}

	res, failure := c.postStream(ctx, payload)
	if res == nil {
		return failure
	}
	defer res.Body.Close()
	return c.read(ctx, res.Body, onText)
}

// retryPlan says whether a request that failed with status should be tried
// again after attempt earlier tries, and how long to wait first. Only a busy or
// broken upstream (429, 5xx) is retried, and only while retryDelays has a slot.
func retryPlan(status int, h http.Header, attempt int) (wait time.Duration, retry bool) {
	retry = status == http.StatusTooManyRequests || status >= 500
	if attempt < len(retryDelays) {
		wait = retryDelays[attempt]
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil {
		if after := time.Duration(secs) * time.Second; after > maxRetryAfter {
			retry = false
		} else if after > wait {
			wait = after
		}
	}
	return wait, retry && attempt < len(retryDelays)
}

// sleep waits d and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

func httpCode(status int) string { return fmt.Sprintf("http-%d", status) }

func httpMessage(provider string, status int, raw []byte) string {
	return fmt.Sprintf("%s error (HTTP %d): %s", provider, status, errMessage(raw))
}

func (c *Client) send(ctx context.Context, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	return c.http.Do(req)
}

// postStream sends one payload, retrying a busy or broken upstream before any
// stream text arrives. On failure the response is nil and the Result says why.
func (c *Client) postStream(ctx context.Context, payload []byte) (*http.Response, Result) {
	for attempt := 0; ; attempt++ {
		res, err := c.send(ctx, payload)
		if err != nil {
			if ctx.Err() != nil {
				return nil, Result{Code: "cancelled"}
			}
			return nil, Result{Code: "network", Message: c.cfg.Provider + " is unreachable (" + err.Error() + ")."}
		}
		if res.StatusCode == http.StatusOK {
			return res, Result{}
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		_ = res.Body.Close()
		if wait, retry := retryPlan(res.StatusCode, res.Header, attempt); retry {
			log.Printf("llm[%s]: HTTP %d, retrying: %s", c.cfg.Provider, res.StatusCode, truncate(string(raw), 200))
			if !sleep(ctx, wait) {
				return nil, Result{Code: "cancelled"}
			}
			continue
		}
		log.Printf("llm[%s]: HTTP %d: %s", c.cfg.Provider, res.StatusCode, truncate(string(raw), 300))
		return nil, Result{
			Code:    httpCode(res.StatusCode),
			Message: httpMessage(c.cfg.Provider, res.StatusCode, raw),
		}
	}
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// Error is OpenAI's {"error":{"message":…}} or a bare {"error":"…"};
	// Message and Type are the flat {"message":…,"type":…} shape some
	// OpenAI-compatible servers use.
	Error   json.RawMessage `json:"error"`
	Message string          `json:"message"`
	Type    string          `json:"type"`
}

// errorText is the error a chunk carries, or "" for an ordinary chunk.
func (ch chunk) errorText() string {
	if len(ch.Error) > 0 && string(ch.Error) != "null" {
		if msg := errMessage([]byte(`{"error":` + string(ch.Error) + `}`)); msg != "no details" {
			return msg
		}
		return "upstream error"
	}
	if ch.Choices == nil && (ch.Message != "" || ch.Type != "") {
		if ch.Message != "" {
			return ch.Message
		}
		return ch.Type
	}
	return ""
}

// read consumes the SSE body. The answer is judged at the end: an error chunk,
// a broken connection, a token-limit stop or no text at all is a failure, even
// after some text went out, so no caller takes a partial answer for a whole one.
func (c *Client) read(ctx context.Context, body io.Reader, onText func(string)) Result {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var (
		textChars int
		finish    string
		failure   string
		done      bool
		sawData   bool
		other     strings.Builder // non-SSE text: a 200 that is really an error body
	)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			// blank separators, `: keep-alive` comments, event: lines — or,
			// when no data line ever comes, a plain JSON error body.
			if !sawData && other.Len() < 64<<10 && !strings.HasPrefix(line, ":") {
				other.WriteString(line)
				other.WriteByte('\n')
			}
			continue
		}
		sawData = true
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			done = true
			break
		}
		var ch chunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			continue
		}
		if msg := ch.errorText(); msg != "" && failure == "" {
			failure = msg
		}
		for _, choice := range ch.Choices {
			if choice.FinishReason != "" {
				finish = choice.FinishReason
			}
			if choice.Delta.Content == "" {
				continue
			}
			textChars += len(choice.Delta.Content)
			if onText != nil {
				onText(choice.Delta.Content)
			}
		}
	}
	if ctx.Err() != nil {
		return Result{Code: "cancelled"} // the caller went away; not a provider failure
	}
	if failure != "" {
		log.Printf("llm[%s]: error in stream: %s", c.cfg.Provider, failure)
		return Result{Code: "upstream", Message: c.cfg.Provider + " error: " + failure}
	}
	if !sawData && strings.TrimSpace(other.String()) != "" {
		msg := errMessage([]byte(other.String()))
		log.Printf("llm[%s]: 200 without a stream: %s", c.cfg.Provider, msg)
		return Result{Code: "upstream", Message: c.cfg.Provider + " error: " + msg}
	}
	// The answer is whole once a finish_reason has arrived, even if the
	// connection then breaks before [DONE] or the trailing usage chunk.
	if err := sc.Err(); finish == "" && (err != nil || !done) {
		log.Printf("llm[%s]: stream cut after %d chars: %v", c.cfg.Provider, textChars, err)
		return Result{Code: "stream-cut", Message: "The answer was cut off. Try again."}
	}
	if finish == "length" {
		log.Printf("llm[%s]: stopped at the token limit after %d chars", c.cfg.Provider, textChars)
		return Result{Code: "truncated", Message: "The answer hit the length limit and was cut off. Try again."}
	}
	if finish == "error" {
		return Result{Code: "upstream", Message: c.cfg.Provider + " stopped with an error. Try again."}
	}
	if finish == "content_filter" {
		log.Printf("llm[%s]: stopped by the content filter after %d chars", c.cfg.Provider, textChars)
		return Result{Code: "upstream", Message: c.cfg.Provider + " stopped early (content_filter). Try again."}
	}
	if textChars == 0 {
		log.Printf("llm[%s]: empty answer (finish %q)", c.cfg.Provider, finish)
		return Result{Code: "empty-stream"}
	}
	return Result{OK: true}
}

// errMessage pulls a readable message out of an error body: OpenAI-style
// {"error":{"message":…}}, a flat {"message":…}, or the raw text.
func errMessage(raw []byte) string {
	var j struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &j) == nil {
		var nested struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(j.Error, &nested) == nil && nested.Message != "" {
			return truncate(nested.Message, 300)
		}
		var flat string
		if json.Unmarshal(j.Error, &flat) == nil && flat != "" {
			return truncate(flat, 300)
		}
		if j.Message != "" {
			return truncate(j.Message, 300)
		}
	}
	if s := strings.TrimSpace(string(raw)); s != "" {
		return truncate(s, 300)
	}
	return "no details"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
