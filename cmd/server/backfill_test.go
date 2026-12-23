// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcp-memory-server/internal/gateway"
	"mcp-memory-server/internal/repository"
)

// fakeEmbedder returns fixed all-zero vectors: no Ollama dependency, and the
// sentinel value lets cleanup restore any pre-existing row it touched.
type fakeEmbedder struct{}

func (fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, gateway.EmbeddingDim)
	}
	return out, nil
}

// TestRunBackfill embeds observations whose owning entities live in different
// projects, and must terminate.
//
// Regression: runBackfill used to call UpdateObservation with an empty
// project, so every update failed ("observation not found in project \"\""),
// nothing was ever embedded, and the embedding-IS-NULL query re-fetched the
// same batch forever (the run only ended when the process was killed).
func TestRunBackfill(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping backfill test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Registered first so it runs last (cleanups are LIFO and must not use a
	// closed pool).
	t.Cleanup(func() { pool.Close() })

	if err := repository.EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	projects := []string{"default", "backfill-test-" + suffix}

	var entityIDs, obsIDs []int
	t.Cleanup(func() {
		// The backfill scans every NULL-embedding row in the database, so
		// restore any pre-existing rows it embedded with the fake vector.
		zeroVec := "[" + strings.Repeat("0,", gateway.EmbeddingDim-1) + "0]"
		_, _ = pool.Exec(ctx, `UPDATE memory_observations SET embedding = NULL WHERE embedding = $1::vector`, zeroVec)
		for _, id := range obsIDs {
			_, _ = pool.Exec(ctx, `DELETE FROM memory_observations WHERE id = $1`, id)
		}
		for _, id := range entityIDs {
			_, _ = pool.Exec(ctx, `DELETE FROM memory_entities WHERE id = $1`, id)
		}
	})

	for i, project := range projects {
		var entityID int
		err := pool.QueryRow(ctx,
			`INSERT INTO memory_entities (project_id, name) VALUES ($1, $2) RETURNING id`,
			project, fmt.Sprintf("backfill-ent-%s-%d", suffix, i),
		).Scan(&entityID)
		if err != nil {
			t.Fatalf("seed entity: %v", err)
		}
		entityIDs = append(entityIDs, entityID)

		var obsID int
		err = pool.QueryRow(ctx,
			`INSERT INTO memory_observations (entity_id, content) VALUES ($1, $2) RETURNING id`,
			entityID, fmt.Sprintf("backfill-obs-%s-%d", suffix, i),
		).Scan(&obsID)
		if err != nil {
			t.Fatalf("seed observation: %v", err)
		}
		obsIDs = append(obsIDs, obsID)
	}

	// Must return instead of looping forever, and must embed every row.
	runBackfill(ctx, pool, fakeEmbedder{})

	for i, project := range projects {
		var embedded bool
		if err := pool.QueryRow(ctx,
			`SELECT embedding IS NOT NULL FROM memory_observations WHERE id = $1`, obsIDs[i],
		).Scan(&embedded); err != nil {
			t.Fatalf("check observation: %v", err)
		}
		if !embedded {
			t.Errorf("observation %d (project %q) still has NULL embedding after backfill", obsIDs[i], project)
		}
	}
}
