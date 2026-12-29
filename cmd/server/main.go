// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/joho/godotenv/autoload"
	mcpgo "github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-memory-server/internal/backup"
	"mcp-memory-server/internal/config"
	httpdelivery "mcp-memory-server/internal/delivery/http"
	mcpdelivery "mcp-memory-server/internal/delivery/mcp"
	"mcp-memory-server/internal/event"
	"mcp-memory-server/internal/gateway"
	"mcp-memory-server/internal/repository"
	"mcp-memory-server/internal/usecase"
)

func main() {
	backfill := flag.Bool("backfill-embeddings", false, "embed all active non-checkpoint observations with NULL or outdated embeddings, then exit")
	flag.Parse()

	ctx := context.Background()
	cfg := config.Load()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("connect to postgres: %v", err)
	}
	defer pool.Close()

	if err := repository.EnsureSchema(ctx, pool); err != nil {
		log.Fatalf("ensure schema: %v", err)
	}

	if *backfill {
		if cfg.OllamaURL == "" {
			log.Fatal("backfill requires OLLAMA_URL to be set")
		}
		runBackfill(ctx, pool, gateway.NewOllamaClient(cfg.OllamaURL, cfg.OllamaEmbedModel))
		return
	}

	// Wire dependencies: repository -> usecase -> delivery.
	memRepo := repository.NewMemoryRepository(pool)
	statsRepo := repository.NewStatsRepository(pool)

	// Embedder: Ollama local if configured, else noop (semantic off).
	var embedder gateway.Embedder
	if cfg.OllamaURL != "" {
		embedder = gateway.NewOllamaClient(cfg.OllamaURL, cfg.OllamaEmbedModel)
	}

	bus := event.NewBus()

	memUC := usecase.NewMemoryUseCase(memRepo, embedder, bus).
		WithEmbedTimeout(cfg.EmbedTimeout).
		WithMinSimilarity(cfg.SemanticMinSimilarity)
	statsUC := usecase.NewStatsUseCase(statsRepo)

	// Graceful shutdown context shared by chat eviction, backup scheduler, and HTTP shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// LLM client: Kilo Gateway (or Ollama-compatible). Only wired if API key is set.
	llmClient := gateway.NewKiloGatewayClient(cfg.KiloGatewayBaseURL, cfg.KiloGatewayAPIKey, cfg.KiloGatewayModel)

	chatUC := usecase.NewChatUseCaseWithContext(ctx, llmClient, memUC)

	handlers := mcpdelivery.NewHandlers(memUC)
	server := mcpdelivery.BuildServer(handlers)
	mcpHandler := mcpgo.NewStreamableHTTPHandler(
		func(*http.Request) *mcpgo.Server { return server },
		&mcpgo.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)

	oauth := httpdelivery.NewOAuthService(cfg)
	tmpl := httpdelivery.MustParseTemplates()
	ui := &httpdelivery.UI{
		Cfg:     cfg,
		UC:      memUC,
		SU:      statsUC,
		Tmpl:    tmpl,
		Session: httpdelivery.NewSession(cfg),
		Chat:    httpdelivery.NewChatHandler(chatUC),
	}

	sse := httpdelivery.NewSSEHandler(bus)

	router := httpdelivery.NewRouter(cfg, mcpHandler, oauth, ui, sse)

	// Auto-backup scheduler (no-op if BACKUP_CRON empty).
	scheduler := backup.NewScheduler(memUC, cfg.BackupDir, cfg.BackupRetention, cfg.BackupCron)
	go scheduler.Start(ctx, cfg.BackupOnStart)

	// Omit short WriteTimeout so long-lived SSE /events and streamable /mcp connections stay open.
	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("mcp-memory-server listening on :%s (%s)", cfg.Port, cfg.Describe())
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	log.Printf("stopped")
}

// runBackfill iterates all active non-checkpoint observations with NULL or
// outdated (< CurrentEmbeddingVersion) embeddings, embeds them in batches using
// contextual "[entity_type] entity_name: content" formatting, and updates only
// embedding/embedding_version without writing memory_history entries.
//
// The id cursor guarantees termination even if some updates fail: a failed row
// is left for the next run instead of being re-fetched forever.
func runBackfill(ctx context.Context, pool *pgxpool.Pool, embedder gateway.Embedder) {
	repo := repository.NewMemoryRepository(pool)

	const batchSize = 50
	total := 0
	lastID := 0
	for {
		rows, err := pool.Query(ctx, `
			SELECT o.id, o.content, e.entity_type, e.name
			FROM memory_observations o
			JOIN memory_entities e ON e.id = o.entity_id
			WHERE e.entity_type NOT IN ('checkpoint', 'checkpoint_trail')
			  AND o.deleted_at IS NULL AND o.valid_until IS NULL
			  AND (o.embedding IS NULL OR o.embedding_version < $1)
			  AND o.id > $2
			ORDER BY o.id LIMIT $3`,
			gateway.CurrentEmbeddingVersion, lastID, batchSize)
		if err != nil {
			log.Fatalf("backfill query: %v", err)
		}
		type pending struct {
			id         int
			content    string
			entityType string
			entityName string
		}
		var batch []pending
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.id, &p.content, &p.entityType, &p.entityName); err != nil {
				rows.Close()
				log.Fatalf("backfill scan: %v", err)
			}
			batch = append(batch, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			log.Fatalf("backfill rows: %v", err)
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}
		lastID = batch[len(batch)-1].id

		texts := make([]string, len(batch))
		for i, p := range batch {
			texts[i] = gateway.FormatObservationForEmbedding(p.entityType, p.entityName, p.content)
		}
		vecs, err := embedder.Embed(ctx, texts)
		if err != nil {
			log.Fatalf("backfill embed: %v", err)
		}
		if len(vecs) != len(batch) {
			log.Fatalf("backfill embed: expected %d vectors, got %d", len(batch), len(vecs))
		}

		updated := 0
		for i, p := range batch {
			if len(vecs[i]) == 0 {
				log.Printf("backfill: skip obs %d: empty embedding returned", p.id)
				continue
			}
			if err := repo.UpdateObservationEmbedding(ctx, p.id, vecs[i], gateway.CurrentEmbeddingVersion); err != nil {
				log.Printf("backfill: skip obs %d: %v", p.id, err)
				continue
			}
			updated++
		}
		total += updated
		log.Printf("backfill: embedded %d observations (%d total)", updated, total)
	}
	log.Printf("backfill complete: %d observations embedded", total)
}
