// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcp-memory-server/internal/gateway"
	"mcp-memory-server/internal/repository"
)

// recordingEmbedder records every text passed to Embed and returns a distinct
// non-zero vector so tests can confirm even previously non-NULL v1 rows were
// actually overwritten.
type recordingEmbedder struct {
	mu    sync.Mutex
	texts []string
}

func (r *recordingEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	r.mu.Lock()
	r.texts = append(r.texts, texts...)
	r.mu.Unlock()
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, gateway.EmbeddingDim)
		v[0] = 1.0
		out[i] = v
	}
	return out, nil
}

func vectorWithFirst(first float32) string {
	var b strings.Builder
	b.WriteByte('[')
	fmt.Fprintf(&b, "%g", first)
	for i := 1; i < gateway.EmbeddingDim; i++ {
		b.WriteString(",0")
	}
	b.WriteByte(']')
	return b.String()
}

// TestRunBackfill embeds active non-checkpoint observations with NULL or stale
// (< CurrentEmbeddingVersion) embeddings using contextual formatting, skips
// checkpoints and inactive rows, emits no observation_updated history entries,
// and terminates cleanly across projects.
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

	// Snapshot any pre-existing rows matching the backfill query so cleanup can
	// restore them verbatim even if a shared DB has leftover data.
	type savedRow struct {
		id      int
		emb     *string
		version int16
	}
	var saved []savedRow
	sRows, err := pool.Query(ctx, `
		SELECT o.id, o.embedding::text, o.embedding_version
		FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.entity_type NOT IN ('checkpoint', 'checkpoint_trail')
		  AND o.deleted_at IS NULL AND o.valid_until IS NULL
		  AND (o.embedding IS NULL OR o.embedding_version < $1)`,
		gateway.CurrentEmbeddingVersion,
	)
	if err != nil {
		t.Fatalf("snapshot pre-existing rows: %v", err)
	}
	for sRows.Next() {
		var sr savedRow
		if err := sRows.Scan(&sr.id, &sr.emb, &sr.version); err != nil {
			sRows.Close()
			t.Fatalf("scan pre-existing row: %v", err)
		}
		saved = append(saved, sr)
	}
	if err := sRows.Err(); err != nil {
		sRows.Close()
		t.Fatalf("snapshot rows err: %v", err)
	}
	sRows.Close()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	otherProject := "backfill-test-" + suffix

	var entityIDs, obsIDs []int
	t.Cleanup(func() {
		for _, sr := range saved {
			_, _ = pool.Exec(ctx,
				`UPDATE memory_observations SET embedding = $2::vector, embedding_version = $3 WHERE id = $1`,
				sr.id, sr.emb, sr.version,
			)
		}
		for _, id := range obsIDs {
			_, _ = pool.Exec(ctx, `DELETE FROM memory_observations WHERE id = $1`, id)
		}
		for _, id := range entityIDs {
			_, _ = pool.Exec(ctx, `DELETE FROM memory_entities WHERE id = $1`, id)
		}
	})

	seedEntity := func(project, entityType, name string) int {
		t.Helper()
		var id int
		err := pool.QueryRow(ctx,
			`INSERT INTO memory_entities (project_id, entity_type, name) VALUES ($1, $2, $3) RETURNING id`,
			project, entityType, name,
		).Scan(&id)
		if err != nil {
			t.Fatalf("seed entity %q: %v", name, err)
		}
		entityIDs = append(entityIDs, id)
		return id
	}
	seedObs := func(entityID int, content string, emb *string, version int16, deleted, superseded bool) int {
		t.Helper()
		var id int
		err := pool.QueryRow(ctx, `
			INSERT INTO memory_observations (entity_id, content, embedding, embedding_version, deleted_at, valid_until)
			VALUES ($1, $2, $3::vector, $4,
				CASE WHEN $5 THEN now() ELSE NULL END,
				CASE WHEN $6 THEN now() ELSE NULL END)
			RETURNING id`,
			entityID, content, emb, version, deleted, superseded,
		).Scan(&id)
		if err != nil {
			t.Fatalf("seed observation %q: %v", content, err)
		}
		obsIDs = append(obsIDs, id)
		return id
	}

	ent0Name := "backfill-ent-" + suffix + "-0"
	ent1Name := "backfill-ent-" + suffix + "-1"
	obs0Content := "backfill-null-" + suffix
	obs1Content := "backfill-v1-" + suffix
	cpContent := "backfill-cp-" + suffix
	trailContent := "backfill-trail-" + suffix
	delContent := "backfill-deleted-" + suffix
	supContent := "backfill-superseded-" + suffix

	oldVec := vectorWithFirst(0.5)
	newVec := vectorWithFirst(1.0)

	ent0ID := seedEntity("default", "project", ent0Name)
	ent1ID := seedEntity(otherProject, "decision", ent1Name)
	cpEntID := seedEntity(otherProject, "checkpoint", "backfill-cp-ent-"+suffix)
	trailEntID := seedEntity(otherProject, "checkpoint_trail", "backfill-trail-ent-"+suffix)

	obsNullID := seedObs(ent0ID, obs0Content, nil, 1, false, false)
	obsV1ID := seedObs(ent1ID, obs1Content, &oldVec, 1, false, false)
	obsCPID := seedObs(cpEntID, cpContent, nil, 1, false, false)
	obsTrailID := seedObs(trailEntID, trailContent, nil, 1, false, false)
	obsDelID := seedObs(ent0ID, delContent, nil, 1, true, false)
	obsSupID := seedObs(ent0ID, supContent, nil, 1, false, true)

	rec := &recordingEmbedder{}
	// Must return instead of looping forever, upgrade NULL and v1 rows, and skip
	// checkpoint and inactive rows.
	runBackfill(ctx, pool, rec)

	// Verify active non-checkpoint rows were upgraded to CurrentEmbeddingVersion with newVec.
	for _, tc := range []struct {
		label string
		id    int
	}{
		{"null row", obsNullID},
		{"v1 row", obsV1ID},
	} {
		var embedded bool
		var ver int16
		var vecText string
		if err := pool.QueryRow(ctx,
			`SELECT embedding IS NOT NULL, embedding_version, COALESCE(embedding::text, '') FROM memory_observations WHERE id = $1`,
			tc.id,
		).Scan(&embedded, &ver, &vecText); err != nil {
			t.Fatalf("check %s: %v", tc.label, err)
		}
		if !embedded {
			t.Errorf("%s (id=%d) still has NULL embedding after backfill", tc.label, tc.id)
		}
		if ver != gateway.CurrentEmbeddingVersion {
			t.Errorf("%s (id=%d) embedding_version = %d, want %d", tc.label, tc.id, ver, gateway.CurrentEmbeddingVersion)
		}
		if vecText != newVec {
			t.Errorf("%s (id=%d) embedding vector was not updated to new vector", tc.label, tc.id)
		}
	}

	// Verify skipped rows stayed NULL and at version 1.
	for _, tc := range []struct {
		label string
		id    int
	}{
		{"checkpoint", obsCPID},
		{"checkpoint_trail", obsTrailID},
		{"soft-deleted", obsDelID},
		{"superseded", obsSupID},
	} {
		var isNull bool
		var ver int16
		if err := pool.QueryRow(ctx,
			`SELECT embedding IS NULL, embedding_version FROM memory_observations WHERE id = $1`,
			tc.id,
		).Scan(&isNull, &ver); err != nil {
			t.Fatalf("check %s: %v", tc.label, err)
		}
		if !isNull {
			t.Errorf("%s row (id=%d) should remain NULL after backfill", tc.label, tc.id)
		}
		if ver != 1 {
			t.Errorf("%s row (id=%d) embedding_version = %d, want 1", tc.label, tc.id, ver)
		}
	}

	// Verify contextual formatting sent to embedder and excluded contents absent.
	want0 := gateway.FormatObservationForEmbedding("project", ent0Name, obs0Content)
	want1 := gateway.FormatObservationForEmbedding("decision", ent1Name, obs1Content)
	if !slices.Contains(rec.texts, want0) {
		t.Errorf("embedder did not receive contextualized text %q; got %v", want0, rec.texts)
	}
	if !slices.Contains(rec.texts, want1) {
		t.Errorf("embedder did not receive contextualized text %q; got %v", want1, rec.texts)
	}
	for _, forbidden := range []string{cpContent, trailContent, delContent, supContent} {
		for _, got := range rec.texts {
			if strings.Contains(got, forbidden) {
				t.Errorf("embedder unexpectedly received skipped row text %q", got)
			}
		}
	}

	// Verify zero observation_updated history entries were written for seeded rows.
	var histCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM memory_history WHERE action = 'observation_updated' AND observation_id = ANY($1::int[])`,
		obsIDs,
	).Scan(&histCount); err != nil {
		t.Fatalf("count observation_updated history: %v", err)
	}
	if histCount != 0 {
		t.Errorf("expected 0 observation_updated history rows from backfill, got %d", histCount)
	}
}
