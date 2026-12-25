package server

import (
	"net/http"
)

// headerOrNil is the header's value, or nil (JSON null) when it is absent.
func headerOrNil(h http.Header, name string) any {
	if v := h.Get(name); v != "" {
		return v
	}
	return nil
}

// TranscribeProviders returns the providers config.Load found, in the order
// the tray menu shows them. The slice is a copy.
func (s *Server) TranscribeProviders() []string {
	return append([]string(nil), s.transcribeProviders...)
}

// TranscribeProvider returns the provider /api/transcribe/stream is using now.
func (s *Server) TranscribeProvider() string {
	return currentProvider(&s.transcribeProvider, s.cfg.TranscribeProvider)
}

// SetTranscribeProvider switches /api/transcribe/stream to provider (see pickProvider).
func (s *Server) SetTranscribeProvider(provider string) bool {
	return pickProvider(&s.transcribeProvider, s.transcribeProviders, provider)
}
