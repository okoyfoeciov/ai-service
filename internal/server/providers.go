package server

import (
	"slices"
	"sync/atomic"
)

// The five routes' provider choices share these two helpers. config.Load finds
// a route's providers and its default; the tray picker may change the choice
// while requests are running, hence the atomic.

// currentProvider is the provider the tray picked for a route, or configured,
// the route's default, when it has picked none.
func currentProvider(picked *atomic.Value, configured string) string {
	if v, ok := picked.Load().(string); ok {
		return v
	}
	return configured
}

// pickProvider makes name a route's provider. It reports false for one that is
// not in enabled, so a stale saved selection or a bogus menu click cannot route
// a request to a service without a key.
func pickProvider(picked *atomic.Value, enabled []string, name string) bool {
	if !slices.Contains(enabled, name) {
		return false
	}
	picked.Store(name)
	return true
}
