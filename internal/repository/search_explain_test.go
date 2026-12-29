// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcp-memory-server/internal/entity"
)

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return pool
}

func cleanupProject(t *testing.T, pool *pgxpool.Pool, project string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM memory_entities WHERE project_id = $1`, project)
		_, _ = pool.Exec(context.Background(), `DELETE FROM memory_history WHERE project_id = $1`, project)
	})
}

func TestHasNonZeroNorm(t *testing.T) {
	cases := []struct {
		name string
		vec  []float32
		want bool
	}{
		{"nil", nil, false},
		{"empty", []float32{}, false},
		{"all zero", []float32{0, 0, 0}, false},
		{"contains NaN", []float32{1, float32(math.NaN()), 0}, false},
		{"contains +Inf", []float32{1, float32(math.Inf(1)), 0}, false},
		{"contains -Inf", []float32{1, float32(math.Inf(-1)), 0}, false},
		{"unit", []float32{0, 1, 0}, true},
		{"negative", []float32{0, -0.25, 0}, true},
		{"smallest positive float32", []float32{math.SmallestNonzeroFloat32}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasNonZeroNorm(tc.vec); got != tc.want {
				t.Errorf("hasNonZeroNorm(%v) = %v, want %v", tc.vec, got, tc.want)
			}
		})
	}
}

func TestSupportsIterativeScanRetriesAfterCanceledCtx(t *testing.T) {
	pool := openTestPool(t)
	repo := NewMemoryRepository(pool).(*postgresMemory)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if got := repo.supportsIterativeScan(canceledCtx); got {
		t.Fatal("supportsIterativeScan(canceledCtx) = true, want false")
	}
	repo.iterativeScanMu.Lock()
	probedAfterErr := repo.iterativeScanProbed
	repo.iterativeScanMu.Unlock()
	if probedAfterErr {
		t.Fatal("iterativeScanProbed = true after canceled context, want false")
	}

	if got := repo.supportsIterativeScan(context.Background()); !got {
		t.Fatal("supportsIterativeScan(liveCtx) = false, want true")
	}
	repo.iterativeScanMu.Lock()
	probedAfterOK := repo.iterativeScanProbed
	repo.iterativeScanMu.Unlock()
	if !probedAfterOK {
		t.Fatal("iterativeScanProbed = false after live context succeeded, want true")
	}
}

func TestSearchZeroVectorGuard(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	repo := NewMemoryRepository(pool)

	project := fmt.Sprintf("test-zerovec-%d", time.Now().UnixNano())
	cleanupProject(t, pool, project)

	const dims = 1024
	zeroVec := make([]float32, dims)
	unitVec := make([]float32, dims)
	unitVec[0] = 1.0
	midVec := make([]float32, dims)
	midVec[0] = 0.7
	midVec[1] = 0.7

	_, err := repo.CreateEntities(ctx, project, []entity.EntityInput{
		{
			Name:         "ZeroVecEntity",
			Type:         "concept",
			Observations: []string{"completely unrelated alpha beta"},
			Embeddings:   [][]float32{zeroVec},
		},
		{
			Name:         "RealVecEntity",
			Type:         "concept",
			Observations: []string{"completely unrelated gamma delta"},
			Embeddings:   [][]float32{unitVec},
		},
		{
			Name: "HydrateOrderEntity",
			Type: "concept",
			Observations: []string{
				"neutral entry with real vector",
				"newer neutral entry with zero vector",
			},
			Embeddings: [][]float32{midVec, zeroVec},
		},
	})
	if err != nil {
		t.Fatalf("CreateEntities: %v", err)
	}

	// Non-zero query vector must match RealVecEntity and never let ZeroVecEntity bypass MinSimilarity.
	results, _, err := repo.SearchWithOptions(ctx, entity.SearchOptions{
		Project:       project,
		Query:         "zxqnomatchtoken",
		Limit:         10,
		MinSimilarity: 0.42,
	}, unitVec)
	if err != nil {
		t.Fatalf("SearchWithOptions(unitVec): %v", err)
	}

	seenReal := false
	for _, r := range results {
		if r.Name == "ZeroVecEntity" {
			t.Fatalf("ZeroVecEntity leaked into semantic results: %+v", results)
		}
		if r.Name == "RealVecEntity" {
			seenReal = true
		}
	}
	if !seenReal {
		t.Fatalf("expected RealVecEntity in results, got %+v", results)
	}

	// Verify hydrateObservations does not let a zero-vector NaN distance outrank a real embedding.
	hydrateResults, _, err := repo.SearchWithOptions(ctx, entity.SearchOptions{
		Project:       project,
		Query:         "neutral",
		Limit:         10,
		MinSimilarity: 0.42,
	}, unitVec)
	if err != nil {
		t.Fatalf("SearchWithOptions(neutral, unitVec): %v", err)
	}
	seenHydrate := false
	for _, r := range hydrateResults {
		if r.Name != "HydrateOrderEntity" {
			continue
		}
		seenHydrate = true
		if len(r.Observations) != 2 {
			t.Fatalf("expected 2 observations on HydrateOrderEntity, got %#v", r.Observations)
		}
		if r.Observations[0] != "neutral entry with real vector" {
			t.Fatalf("zero-vector observation ranked first in hydration: %#v", r.Observations)
		}
	}
	if !seenHydrate {
		t.Fatalf("expected HydrateOrderEntity in results, got %+v", hydrateResults)
	}

	// Zero query vector must skip semantic channel entirely.
	zeroResults, _, err := repo.SearchWithOptions(ctx, entity.SearchOptions{
		Project:       project,
		Query:         "zxqnomatchtoken",
		Limit:         10,
		MinSimilarity: 0.42,
	}, zeroVec)
	if err != nil {
		t.Fatalf("SearchWithOptions(zeroVec): %v", err)
	}
	if len(zeroResults) != 0 {
		t.Fatalf("expected no results for zero queryVec and unmatched lexical query, got %+v", zeroResults)
	}
}

func TestSearchPriorityPreventsOldAnchorTruncation(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	repo := NewMemoryRepository(pool)

	project := fmt.Sprintf("test-prio-%d", time.Now().UnixNano())
	cleanupProject(t, pool, project)

	inputs := make([]entity.EntityInput, 0, 131)
	inputs = append(inputs, entity.EntityInput{
		Name:         "OldAnchor",
		Type:         "concept",
		Observations: []string{"deploys services inside docker containers"},
	})
	for i := 1; i <= 130; i++ {
		inputs = append(inputs, entity.EntityInput{
			Name:         fmt.Sprintf("NoiseItem%03d", i),
			Type:         "concept",
			Observations: []string{fmt.Sprintf("unrelated service note %d mentioning docker", i)},
		})
	}
	if _, err := repo.CreateEntities(ctx, project, inputs); err != nil {
		t.Fatalf("CreateEntities: %v", err)
	}

	results, _, err := repo.SearchWithOptions(ctx, entity.SearchOptions{
		Project: project,
		Query:   "OldAnchor docker",
		Limit:   10,
	}, nil)
	if err != nil {
		t.Fatalf("SearchWithOptions: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected results for OldAnchor docker, got none")
	}
	found := false
	for _, r := range results {
		if r.Name == "OldAnchor" {
			found = true
			break
		}
	}
	if !found {
		names := make([]string, len(results))
		for i, r := range results {
			names[i] = r.Name
		}
		t.Fatalf("OldAnchor was truncated out of results: %v", names)
	}
	if results[0].Name != "OldAnchor" {
		t.Fatalf("expected OldAnchor ranked first, got %q", results[0].Name)
	}
}

func TestBuildSearchSQLExplainUsesIndexes(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()

	project := fmt.Sprintf("test-explain-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM memory_entities WHERE project_id = $1`, project)
		_, _ = pool.Exec(context.Background(), `VACUUM ANALYZE memory_entities`)
		_, _ = pool.Exec(context.Background(), `VACUUM ANALYZE memory_observations`)
	})

	// Seed enough rows and flush GIN pending lists so planner estimates match steady-state usage.
	if _, err := pool.Exec(ctx, `
		INSERT INTO memory_entities (project_id, name, entity_type)
		SELECT $1, 'ExplainEntity' || g, 'concept'
		FROM generate_series(1, 2000) g
	`, project); err != nil {
		t.Fatalf("seed entities: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO memory_observations (entity_id, content, embedding)
		SELECT e.id,
		       'observation about service ' || e.name || CASE WHEN e.id % 200 = 0 THEN ' rarepostgres raredocker' ELSE ' alpha beta gamma delta' END,
		       array_fill(CASE WHEN e.id % 2 = 0 THEN 0.01::float4 ELSE -0.01::float4 END, ARRAY[1024])::vector
		FROM memory_entities e
		WHERE e.project_id = $1
	`, project); err != nil {
		t.Fatalf("seed observations: %v", err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE memory_entities`); err != nil {
		t.Fatalf("vacuum entities: %v", err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE memory_observations`); err != nil {
		t.Fatalf("vacuum observations: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, stmt := range []string{
		`SET LOCAL enable_seqscan = off`,
		`SET LOCAL pg_trgm.similarity_threshold = 0.35`,
		`SET LOCAL hnsw.ef_search = 100`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("Exec(%s): %v", stmt, err)
		}
	}

	unitVec := make([]float32, 1024)
	unitVec[0] = 1.0
	query := "rarepostgres raredocker"
	tokens := searchTokens(query)
	likePatterns := buildLikePatterns(tokens)
	orTSQuery := buildOrTSQuery(query)

	explainSQL := "EXPLAIN (COSTS OFF) " + buildSearchSQL(true)
	rows, err := tx.Query(ctx, explainSQL,
		"",
		query,
		[]string(nil),
		[]string(nil),
		tokens,
		likePatterns,
		orTSQuery,
		false,
		false,
		40,
		10,
		vecLiteral(unitVec),
		defaultMinSimilarity,
	)
	if err != nil {
		t.Fatalf("EXPLAIN query failed: %v", err)
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}

	plan := strings.Join(lines, "\n")
	for _, line := range lines {
		if strings.Contains(line, "Index") || strings.Contains(line, "BitmapOr") || strings.Contains(line, "Seq Scan") {
			t.Logf("PLAN: %s", strings.TrimSpace(line))
		}
	}

	wantIndexes := []string{
		"idx_entities_search_tsv",
		"idx_entities_name_trgm_ops",
		"idx_observations_content_tsv",
		"idx_observations_embedding_hnsw",
	}
	for _, idx := range wantIndexes {
		if !strings.Contains(plan, idx) {
			t.Errorf("expected plan to use index %s; full plan:\n%s", idx, plan)
		}
	}
}
