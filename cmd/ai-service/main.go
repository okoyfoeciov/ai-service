// Command ai-service is the localhost LLM backend for comart (its Chrome
// extension: word explanations and pronunciations; its desktop app:
// transcription, the writing check, Ask and screenshots) and Cairn's Memoir
// tab (proofreading). It binds to loopback and nothing fronts it, so
// loopback is the trust boundary.
// run.sh starts it under the launchd agent (macOS) or systemd user unit
// (Linux) that install.sh writes.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"ai-service/internal/config"
	"ai-service/internal/server"
	"ai-service/internal/store"
	"ai-service/internal/tray"
)

// The cache rows the tray pickers write, so each chosen provider survives a
// restart. They never expire.
const (
	savedTranscribeProviderKey = "transcribe:provider"
	savedLiveProviderKey       = "live:provider"
	savedExplainProviderKey    = "explain:provider"
	savedAskProviderKey        = "ask:provider"
	savedMemoirProviderKey     = "memoir:provider"
)

func main() {
	cfg, missing, err := config.Load()
	if err != nil {
		// A configuration that makes the model routing unclear is not run at
		// all: the service manager keeps retrying and the reason is in the log.
		log.Fatalf("config: %v", err)
	}
	for _, m := range missing {
		log.Printf("WARNING: %s is missing — its feature reports an error until you add it and restart the service", m)
	}

	dbPath := os.Getenv("CACHE_DB")
	// run.sh always sets CACHE_DB (by default to data/cache.db in its own
	// directory); this fallback only matters for a binary started by hand, and
	// assumes ~/ai-service.
	if dbPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		dbPath = filepath.Join(home, "ai-service", "data", "cache.db")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		log.Fatalf("create data dir: %v", err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("open cache store: %v", err)
	}
	defer st.Close()

	// SIGINT/SIGTERM cancels ctx, which starts the HTTP shutdown below.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app := server.New(cfg, st)

	// A saved tray choice wins over the config default, but only when that
	// provider still has a key: removing a key must not leave a route pointing
	// at a service that is no longer configured.
	multiTranscribe := len(cfg.TranscribeProviders) > 1
	multiLive := len(cfg.LiveProviders) > 1
	multiExplain := len(cfg.ExplainProviders) > 1
	multiAsk := len(cfg.AskProviders) > 1
	multiMemoir := len(cfg.MemoirProviders) > 1
	picker := multiTranscribe || multiLive || multiExplain || multiAsk || multiMemoir
	if multiTranscribe {
		if saved, ok := st.Get(savedTranscribeProviderKey); ok && app.SetTranscribeProvider(saved) {
			cfg.TranscribeProvider = saved
			log.Printf("transcribe provider: %s (saved by the tray picker)", saved)
		}
	}
	if multiLive {
		if saved, ok := st.Get(savedLiveProviderKey); ok && app.SetLiveProvider(saved) {
			cfg.LiveProvider = saved
			log.Printf("live provider: %s (saved by the tray picker)", saved)
		}
	}
	if multiExplain {
		saved, ok := st.Get(savedExplainProviderKey)
		if next, retired := config.RetiredExplainProviders[saved]; ok && retired {
			saved = next
		}
		if ok && app.SetExplainProvider(saved) {
			cfg.ExplainProvider = saved
			log.Printf("explain provider: %s (saved by the tray picker)", saved)
		}
	}
	if multiAsk {
		if saved, ok := st.Get(savedAskProviderKey); ok && app.SetAskProvider(saved) {
			cfg.AskProvider = saved
			log.Printf("ask provider: %s (saved by the tray picker)", saved)
		}
	}
	if multiMemoir {
		if saved, ok := st.Get(savedMemoirProviderKey); ok && app.SetMemoirProvider(saved) {
			cfg.MemoirProvider = saved
			log.Printf("memoir provider: %s (saved by the tray picker)", saved)
		}
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           app,
		ReadHeaderTimeout: 10 * time.Second, // slowloris guard on headers only
		// No WriteTimeout: it would cut off a long SSE stream or a slow Memoir
		// answer. No ReadTimeout either: each handler caps its own body size
		// (5 MiB JSON, 25 MiB /api/transcribe/stream) instead, but for the PC's
		// sound on /api/live, which goes on for as long as the captions do.
	}

	srv.RegisterOnShutdown(app.EndLive)

	// Graceful shutdown: drain in-flight requests, then close the store, which
	// checkpoints the WAL. Merriam-Webster lookups that are still running
	// after their request ends are not waited for; at worst their cache write
	// is lost. The two budgets (10 s + 5 s) stay under launchd's default 20 s
	// exit timeout; systemd allows 90 s.
	var trayActive atomic.Bool
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		stop() // a second SIGINT/SIGTERM now kills the process at once
		log.Println("shutting down…")
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			// Handlers still running (a long SSE stream): cut them off so their
			// model calls abort.
			_ = srv.Close()
		}
		// Close returns before the handlers it cut off have unwound; wait for
		// them before the store closes. Its own budget, not what is left of
		// Shutdown's.
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		app.Drain(dctx)
		// macOS keeps the process in Cocoa's event loop; the tray must quit
		// before main can return and close the store.
		if trayActive.Load() {
			tray.Quit()
		}
	}()

	log.Printf("transcribe route: %s", cfg.TranscribeRoute())
	log.Printf("live route: %s", cfg.LiveRoute())
	log.Printf("explain route: %s", cfg.ExplainRoute())
	log.Printf("ask route: %s", cfg.AskRoute())
	log.Printf("memoir route: %s", cfg.MemoirRoute())
	log.Printf("ai-service listening on http://%s  (cache: %s)", cfg.ListenAddr, dbPath)

	// ListenAndServe blocks, so it runs beside the tray event loop. On macOS
	// systray.Run must own the main goroutine (Cocoa); on Linux it waits on
	// D-Bus. When no route has more than one provider there is nothing to
	// pick, so the process simply waits for the signal above.
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()
	if picker {
		log.Printf("tray: multiple providers are configured; the pickers are in the menu bar")
		trayActive.Store(true)
		tray.Run(app, func(kind, provider string) {
			switch kind {
			case tray.PickTranscribe:
				st.Set(savedTranscribeProviderKey, provider, 0)
			case tray.PickLive:
				st.Set(savedLiveProviderKey, provider, 0)
			case tray.PickExplain:
				st.Set(savedExplainProviderKey, provider, 0)
			case tray.PickAsk:
				st.Set(savedAskProviderKey, provider, 0)
			case tray.PickMemoir:
				st.Set(savedMemoirProviderKey, provider, 0)
			}
		})
		trayActive.Store(false)
	}
	// Shutdown returns as soon as Shutdown starts, not when it ends; wait for
	// the drain before the deferred st.Close() and the process exit.
	<-shutdownDone
	log.Println("stopped")
}
