package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	v1 "github.com/dhanushb/llm-gateway/api/v1"
	"github.com/dhanushb/llm-gateway/internal/config"
	"github.com/dhanushb/llm-gateway/internal/middleware"
	"github.com/dhanushb/llm-gateway/internal/observe"
	"github.com/dhanushb/llm-gateway/internal/providers"
	"github.com/dhanushb/llm-gateway/internal/providers/anthropic"
	"github.com/dhanushb/llm-gateway/internal/providers/gemini"
	"github.com/dhanushb/llm-gateway/internal/providers/ollama"
	"github.com/dhanushb/llm-gateway/internal/providers/openai"
	"github.com/dhanushb/llm-gateway/internal/router"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("gateway: %v", err)
	}
}

func run() error {
	cfgPath := "config.yaml"
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}

	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	ctx := context.Background()

	// --- Observability ---
	store, err := observe.NewPostgresStore(ctx, cfg.Postgres.DSN, int32(cfg.Postgres.MaxConns))
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer store.Close()

	logWriter := observe.NewWriter(store, 512, cfg.Postgres.Workers)
	defer logWriter.Close()

	// --- Providers + circuit breakers ---
	ps := make([]providers.Provider, 0, len(cfg.Providers))
	breakers := make([]*router.Breaker, 0, len(cfg.Providers))

	for _, pc := range cfg.Providers {
		var p providers.Provider
		switch pc.Name {
		case "openai":
			p = openai.New(pc)
		case "anthropic":
			p = anthropic.New(pc)
		case "gemini":
			p = gemini.New(pc)
		case "ollama":
			p = ollama.New(pc)
		default:
			return fmt.Errorf("unknown provider %q", pc.Name)
		}
		ps = append(ps, p)
		breakers = append(breakers, router.NewBreaker(pc.FailureThreshold, time.Duration(pc.OpenTimeoutSec)*time.Second))
	}

	sel := router.NewSelector(ps, breakers, cfg.Tenants)

	// --- HTTP ---
	h := v1.NewHandler(sel, logWriter, cfg)

	r := chi.NewRouter()
	r.Use(chimw.RequestID)
	r.Use(chimw.Recoverer)

	r.Get("/healthz", h.Health)

	r.Group(func(r chi.Router) {
		r.Use(middleware.Auth(cfg))
		r.Use(middleware.RateLimit(cfg))
		r.Post("/v1/complete", h.Complete)
	})

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:      r,
		ReadTimeout:  time.Duration(cfg.Server.ReadTimeout) * time.Second,
		WriteTimeout: time.Duration(cfg.Server.WriteTimeout) * time.Second,
	}

	// --- Graceful shutdown ---
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("gateway: listening on :%d", cfg.Server.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("gateway: serve error: %v", err)
		}
	}()

	<-quit
	log.Println("gateway: shutting down")

	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutCtx)
}
