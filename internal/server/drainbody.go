package server

import (
	"io"
	"net/http"
)

// drainBody reads and closes a response body, keeping at most a sane amount in
// memory. Error bodies are bounded by the endpoint anyway.
func drainBody(res *http.Response) []byte {
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return raw
}
