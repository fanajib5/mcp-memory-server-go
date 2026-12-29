// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"mcp-memory-server/internal/entity"
	"mcp-memory-server/internal/gateway"
	"mcp-memory-server/internal/repository"
)

const (
	evalDefaultAxis = 1023
	evalTrueSim     = 0.82
	evalNoiseSim    = 0.32
	evalWeakSim     = 0.38
)

// evalEmbedder maps curated contextualized strings ("[type] name: content") and
// query strings to deterministic 1024-dim unit vectors with controlled cosine
// similarities mimicking bge-m3 distributions. Any unmapped string returns the
// reserved orthogonal axis (evalDefaultAxis) and is recorded in missing so
// tests can catch stale/mismatched embedding keys immediately.
type evalEmbedder struct {
	mu      sync.Mutex
	vectors map[string][]float32
	missing []string
}

func newEvalEmbedder() *evalEmbedder {
	return &evalEmbedder{vectors: make(map[string][]float32)}
}

func (e *evalEmbedder) set(text string, vec []float32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vectors[text] = vec
}

func (e *evalEmbedder) setObs(entityType, entityName, content string, vec []float32) {
	e.set(gateway.FormatObservationForEmbedding(entityType, entityName, content), vec)
}

func (e *evalEmbedder) missingTexts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.missing))
	copy(out, e.missing)
	return out
}

func (e *evalEmbedder) assertAllMapped(t *testing.T) {
	t.Helper()
	if m := e.missingTexts(); len(m) > 0 {
		t.Fatalf("evalEmbedder encountered unmapped texts: %q", m)
	}
}

func (e *evalEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if v, ok := e.vectors[text]; ok {
			out[i] = v
			continue
		}
		e.missing = append(e.missing, text)
		out[i] = evalBasisVec(evalDefaultAxis)
	}
	return out, nil
}

// evalBasisVec returns a unit vector along basis axis (1.0 at axis, 0 elsewhere).
func evalBasisVec(axis int) []float32 {
	v := make([]float32, gateway.EmbeddingDim)
	v[axis] = 1
	return v
}

// evalCosVec returns a unit vector with exact cosine similarity cosSim to
// evalBasisVec(mainAxis) and 0.0 similarity to every axis except mainAxis and orthAxis.
func evalCosVec(mainAxis, orthAxis int, cosSim float64) []float32 {
	v := make([]float32, gateway.EmbeddingDim)
	v[mainAxis] = float32(cosSim)
	v[orthAxis] = float32(math.Sqrt(1.0 - cosSim*cosSim))
	return v
}

// evalVecLiteral formats a float32 slice as a pgvector literal string.
func evalVecLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%g", x)
	}
	b.WriteByte(']')
	return b.String()
}

// TestEvalNoiseRejection verifies bge-m3-like unrelated background noise (0.32 < 0.42)
// is excluded from results and does not bump last_accessed_at.
func TestEvalNoiseRejection(t *testing.T) {
	const (
		qAxis   = 1
		trueO   = 101
		noiseO1 = 102
		noiseO2 = 103
		query   = "database connection pooling strategy"
	)

	emb := newEvalEmbedder()
	emb.set(query, evalBasisVec(qAxis))
	emb.setObs("decision", "PgBouncerDecision", "Use transaction pooling for serverless workers", evalCosVec(qAxis, trueO, evalTrueSim))
	emb.setObs("concept", "NoiseOne", "Quarterly marketing budget breakdown", evalCosVec(qAxis, noiseO1, evalNoiseSim))
	emb.setObs("concept", "NoiseTwo", "Office chair ergonomic checklist", evalCosVec(qAxis, noiseO2, evalNoiseSim))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalnoise", []entity.EntityInput{
		{Name: "PgBouncerDecision", Type: "decision", Observations: []string{"Use transaction pooling for serverless workers"}},
		{Name: "NoiseOne", Type: "concept", Observations: []string{"Quarterly marketing budget breakdown"}},
		{Name: "NoiseTwo", Type: "concept", Observations: []string{"Office chair ergonomic checklist"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}

	hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalnoise", Query: query})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	emb.assertAllMapped(t)

	if len(hits) != 1 || hits[0].Name != "PgBouncerDecision" {
		t.Fatalf("hits = %+v, want only PgBouncerDecision", hits)
	}

	for _, noiseName := range []string{"NoiseOne", "NoiseTwo"} {
		var la *string
		if err := h.pool.QueryRow(ctx,
			`SELECT to_char(last_accessed_at, 'YYYY-MM-DD') FROM memory_entities WHERE project_id='evalnoise' AND name=$1`,
			noiseName,
		).Scan(&la); err != nil {
			t.Fatalf("check %s last_accessed_at: %v", noiseName, err)
		}
		if la != nil {
			t.Errorf("%s last_accessed_at = %q, want NULL (noise must not be touched)", noiseName, *la)
		}
	}

	var trueLA *string
	if err := h.pool.QueryRow(ctx,
		`SELECT to_char(last_accessed_at, 'YYYY-MM-DD') FROM memory_entities WHERE project_id='evalnoise' AND name='PgBouncerDecision'`,
	).Scan(&trueLA); err != nil {
		t.Fatalf("check PgBouncerDecision last_accessed_at: %v", err)
	}
	if trueLA == nil {
		t.Errorf("PgBouncerDecision last_accessed_at is NULL, want non-NULL after matched search")
	}
}

// TestEvalRRFExactIdentifierWin verifies exact identifier queries ("pg_hba",
// "embedded-postgres", "Sekoolah.id") surface the matching entity at rank #1
// while rejecting a more recent unrelated entity with cosine similarity 0.38.
func TestEvalRRFExactIdentifierWin(t *testing.T) {
	queries := []string{"pg_hba", "embedded-postgres", "Sekoolah.id"}
	emb := newEvalEmbedder()
	for i, q := range queries {
		axis := 10 + i
		emb.set(q, evalBasisVec(axis))
		// Unrelated entity gets cosine 0.38 (< 0.42) to each query axis via orthogonal slots.
		emb.setObs("concept", fmt.Sprintf("SemanticDistractor%d", i), fmt.Sprintf("unrelated prose entry %d", i), evalCosVec(axis, 200+i, evalWeakSim))
	}
	emb.setObs("concept", "PostgresNotes", "config pg_hba.conf file controls auth", evalBasisVec(50))
	emb.setObs("concept", "PostgresNotes", "uses embedded_postgres at 55432 for tests", evalBasisVec(51))
	emb.setObs("concept", "PostgresNotes", "entity Sekoolah.id done", evalBasisVec(52))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	// Insert target first so distractors are newer and have higher IDs.
	if _, err := h.mem.CreateEntities(ctx, "evalrrf", []entity.EntityInput{
		{
			Name: "PostgresNotes",
			Type: "concept",
			Observations: []string{
				"config pg_hba.conf file controls auth",
				"uses embedded_postgres at 55432 for tests",
				"entity Sekoolah.id done",
			},
		},
	}); err != nil {
		t.Fatalf("create PostgresNotes: %v", err)
	}
	for i := range queries {
		if _, err := h.mem.CreateEntities(ctx, "evalrrf", []entity.EntityInput{
			{
				Name:         fmt.Sprintf("SemanticDistractor%d", i),
				Type:         "concept",
				Observations: []string{fmt.Sprintf("unrelated prose entry %d", i)},
			},
		}); err != nil {
			t.Fatalf("create distractor %d: %v", i, err)
		}
	}

	for _, q := range queries {
		hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalrrf", Query: q})
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		if len(hits) != 1 || hits[0].Name != "PostgresNotes" {
			t.Errorf("search %q = %+v, want only PostgresNotes at #1", q, hits)
		}
	}
	emb.assertAllMapped(t)
}

// TestEvalCrossFieldAndCrossObservationAND verifies AND matching works across
// entity name + observation ("PostgresNotes pg_hba") and across two distinct
// observations on the same entity ("pg_hba.conf embedded_postgres").
func TestEvalCrossFieldAndCrossObservationAND(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("PostgresNotes pg_hba", evalBasisVec(1))
	emb.set("pg_hba.conf embedded_postgres", evalBasisVec(2))
	emb.setObs("concept", "PostgresNotes", "config pg_hba.conf file controls auth", evalBasisVec(30))
	emb.setObs("concept", "PostgresNotes", "uses embedded_postgres at 55432 for tests", evalBasisVec(31))
	emb.setObs("concept", "PartialOnly", "mentions pg_hba.conf without embedded runner", evalBasisVec(32))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evaland", []entity.EntityInput{
		{
			Name: "PostgresNotes",
			Type: "concept",
			Observations: []string{
				"config pg_hba.conf file controls auth",
				"uses embedded_postgres at 55432 for tests",
			},
		},
		{
			Name:         "PartialOnly",
			Type:         "concept",
			Observations: []string{"mentions pg_hba.conf without embedded runner"},
		},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}

	hits1, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evaland", Query: "PostgresNotes pg_hba"})
	if err != nil {
		t.Fatalf("cross-field search: %v", err)
	}
	if len(hits1) == 0 || hits1[0].Name != "PostgresNotes" {
		t.Fatalf("cross-field search = %+v, want PostgresNotes at #1", hits1)
	}

	hits2, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evaland", Query: "pg_hba.conf embedded_postgres"})
	if err != nil {
		t.Fatalf("cross-observation search: %v", err)
	}
	if len(hits2) == 0 || hits2[0].Name != "PostgresNotes" {
		t.Fatalf("cross-observation search = %+v, want PostgresNotes at #1", hits2)
	}
	emb.assertAllMapped(t)
}

// TestEvalMultiWordORFallback verifies a query where 2 of 3 words match still
// retrieves the relevant entity in hybrid mode with orthogonal embeddings, and
// ranks below a full 3-of-3 match.
func TestEvalMultiWordORFallback(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("coolify traefik nonexistentword", evalBasisVec(1))
	emb.setObs("tool", "PartialDeploy", "coolify traefik proxy configuration", evalBasisVec(20))
	emb.setObs("tool", "FullDeploy", "coolify traefik nonexistentword setup", evalBasisVec(21))
	emb.setObs("concept", "Unrelated", "completely different gardening note", evalBasisVec(22))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalor", []entity.EntityInput{
		{Name: "PartialDeploy", Type: "tool", Observations: []string{"coolify traefik proxy configuration"}},
		{Name: "Unrelated", Type: "concept", Observations: []string{"completely different gardening note"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}

	// Only 2 of 3 words match PartialDeploy.
	orOnly, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project: "evalor",
		Query:   "coolify traefik nonexistentword",
	})
	if err != nil {
		t.Fatalf("OR fallback search: %v", err)
	}
	if len(orOnly) != 1 || orOnly[0].Name != "PartialDeploy" {
		t.Fatalf("OR fallback hits = %+v, want only PartialDeploy", orOnly)
	}

	// Adding a full 3-of-3 match must rank above the 2-of-3 OR fallback hit.
	if _, err := h.mem.CreateEntities(ctx, "evalor", []entity.EntityInput{
		{Name: "FullDeploy", Type: "tool", Observations: []string{"coolify traefik nonexistentword setup"}},
	}); err != nil {
		t.Fatalf("create FullDeploy: %v", err)
	}
	ranked, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project: "evalor",
		Query:   "coolify traefik nonexistentword",
	})
	if err != nil {
		t.Fatalf("ranked search: %v", err)
	}
	emb.assertAllMapped(t)
	if len(ranked) != 2 || ranked[0].Name != "FullDeploy" || ranked[1].Name != "PartialDeploy" {
		t.Fatalf("ranked hits = %+v, want [FullDeploy, PartialDeploy]", ranked)
	}
}

// TestEvalTrigramFuzzyEntityName verifies minor entity name typos resolve via
// pg_trgm GIN trigram matching when semantic similarity is orthogonal (0.0).
func TestEvalTrigramFuzzyEntityName(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("PostgrsNotes", evalBasisVec(1))
	emb.setObs("concept", "PostgresNotes", "database tuning notes", evalBasisVec(20))
	emb.setObs("concept", "RedisNotes", "cache eviction notes", evalBasisVec(21))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evaltrgm", []entity.EntityInput{
		{Name: "PostgresNotes", Type: "concept", Observations: []string{"database tuning notes"}},
		{Name: "RedisNotes", Type: "concept", Observations: []string{"cache eviction notes"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}

	hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evaltrgm", Query: "PostgrsNotes"})
	if err != nil {
		t.Fatalf("fuzzy search: %v", err)
	}
	emb.assertAllMapped(t)
	if len(hits) != 1 || hits[0].Name != "PostgresNotes" {
		t.Fatalf("fuzzy hits = %+v, want only PostgresNotes", hits)
	}
}

// TestEvalEvergreenOutranksFreshWeak verifies bounded recency ([0.75, 1.0],
// 90d decay) lets a 120-day-old strong hybrid match (lex + cosine 0.82) outrank
// a 1-day-old weak semantic-only match (cosine 0.48).
func TestEvalEvergreenOutranksFreshWeak(t *testing.T) {
	const (
		qAxis = 1
		query = "immutable ledger archival policy"
	)
	emb := newEvalEmbedder()
	emb.set(query, evalBasisVec(qAxis))
	emb.setObs("decision", "EvergreenDecision", "immutable ledger archival policy keeps seven year audit trail", evalCosVec(qAxis, 100, evalTrueSim))
	emb.setObs("concept", "FreshWeakNote", "temporary scratch note from yesterday", evalCosVec(qAxis, 101, 0.48))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalrecency", []entity.EntityInput{
		{Name: "EvergreenDecision", Type: "decision", Observations: []string{"immutable ledger archival policy keeps seven year audit trail"}},
		{Name: "FreshWeakNote", Type: "concept", Observations: []string{"temporary scratch note from yesterday"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `
		UPDATE memory_entities
		SET created_at = now() - interval '120 days',
		    last_accessed_at = now() - interval '120 days'
		WHERE project_id = 'evalrecency' AND name = 'EvergreenDecision'
	`); err != nil {
		t.Fatalf("backdate EvergreenDecision: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `
		UPDATE memory_entities
		SET created_at = now() - interval '1 day',
		    last_accessed_at = now() - interval '1 day'
		WHERE project_id = 'evalrecency' AND name = 'FreshWeakNote'
	`); err != nil {
		t.Fatalf("backdate FreshWeakNote: %v", err)
	}

	hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalrecency", Query: query})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	emb.assertAllMapped(t)

	if len(hits) != 2 {
		t.Fatalf("hits len = %d (%+v), want 2", len(hits), hits)
	}
	if hits[0].Name != "EvergreenDecision" || hits[1].Name != "FreshWeakNote" {
		t.Fatalf("ranking = [%s, %s], want [EvergreenDecision, FreshWeakNote]", hits[0].Name, hits[1].Name)
	}
	if hits[0].Score == nil || hits[1].Score == nil || *hits[0].Score <= *hits[1].Score {
		t.Errorf("scores = (%v, %v), want EvergreenDecision > FreshWeakNote", hits[0].Score, hits[1].Score)
	}
	// Verify bounded recency factor at 120 days keeps score >= 0.75 of a fresh identical hybrid hit.
	expectedEvergreenRecency := 0.75 + 0.25*math.Exp(-120.0/90.0)
	expectedEvergreenScore := (2.0 / 61.0) * expectedEvergreenRecency
	if math.Abs(*hits[0].Score-expectedEvergreenScore) > 0.002 {
		t.Errorf("EvergreenDecision score = %.6f, want ~%.6f", *hits[0].Score, expectedEvergreenScore)
	}
}

// TestEvalExactEntityNameBonus verifies exact entity name bonus (+0.035) ranks
// an exact name match #1 even when another entity matches semantically (0.82)
// and lexically in its observation text.
func TestEvalExactEntityNameBonus(t *testing.T) {
	const (
		qAxis = 1
		query = "MIS-APAR"
	)
	emb := newEvalEmbedder()
	emb.set(query, evalBasisVec(qAxis))
	emb.setObs("project", "MIS-APAR", "fire extinguisher inspection platform", evalBasisVec(50))
	emb.setObs("concept", "MentioningEntity", "integration checklist references MIS-APAR webhook flow", evalCosVec(qAxis, 51, evalTrueSim))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalexact", []entity.EntityInput{
		{Name: "MIS-APAR", Type: "project", Observations: []string{"fire extinguisher inspection platform"}},
		{Name: "MentioningEntity", Type: "concept", Observations: []string{"integration checklist references MIS-APAR webhook flow"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}

	hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalexact", Query: query})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	emb.assertAllMapped(t)
	if len(hits) != 2 || hits[0].Name != "MIS-APAR" {
		t.Fatalf("hits = %+v, want MIS-APAR ranked #1", hits)
	}
}

// TestEvalCheckpointExclusionAndOptIn verifies both checkpoint and
// checkpoint_trail entities are excluded from default Search and GetTopEntities,
// and returned when IncludeCheckpoints or explicit EntityTypes opt them in.
func TestEvalCheckpointExclusionAndOptIn(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("sessionmarker", evalBasisVec(1))
	emb.setObs("project", "RealProject", "sessionmarker active backend project", evalBasisVec(10))
	// Internal checkpoint types must NOT be sent to embedder.

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalcp", []entity.EntityInput{
		{Name: "RealProject", Type: "project", Observations: []string{"sessionmarker active backend project"}},
		{Name: "evalcp:checkpoint:active", Type: "checkpoint", Observations: []string{"sessionmarker active state"}},
		{Name: "evalcp:checkpoint:trail", Type: "checkpoint_trail", Observations: []string{"sessionmarker breadcrumb trail"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}

	// Default Search excludes both checkpoint types.
	defHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalcp", Query: "sessionmarker"})
	if err != nil {
		t.Fatalf("default search: %v", err)
	}
	if len(defHits) != 1 || defHits[0].Name != "RealProject" {
		t.Fatalf("default search = %+v, want only RealProject", defHits)
	}

	// GetTopEntities excludes both checkpoint types.
	top, err := repository.NewMemoryRepository(h.pool).GetTopEntities(ctx, "evalcp", 10)
	if err != nil {
		t.Fatalf("GetTopEntities: %v", err)
	}
	if len(top) != 1 || top[0].Name != "RealProject" {
		t.Fatalf("GetTopEntities = %+v, want only RealProject", top)
	}

	// IncludeCheckpoints=true surfaces all three.
	inclHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:            "evalcp",
		Query:              "sessionmarker",
		IncludeCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("IncludeCheckpoints search: %v", err)
	}
	if len(inclHits) != 3 {
		t.Fatalf("IncludeCheckpoints hits = %+v, want 3", inclHits)
	}

	// EntityTypes=["checkpoint"] surfaces only checkpoint.
	cpOnly, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:     "evalcp",
		Query:       "sessionmarker",
		EntityTypes: []string{"checkpoint"},
	})
	if err != nil {
		t.Fatalf("EntityTypes=[checkpoint] search: %v", err)
	}
	if len(cpOnly) != 1 || cpOnly[0].Name != "evalcp:checkpoint:active" {
		t.Fatalf("EntityTypes=[checkpoint] hits = %+v, want [evalcp:checkpoint:active]", cpOnly)
	}

	// Also ensures checkpoint/checkpoint_trail were never passed to the embedder.
	emb.assertAllMapped(t)
}

// TestEvalTemporalSupersedingAndSoftDelete verifies superseded observations appear
// only in HistoricalObservations when IncludeHistorical is true, soft-deleted
// observations stay hidden everywhere, and IncludeHistorical skips TouchAccessed.
func TestEvalTemporalSupersedingAndSoftDelete(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("oldcache", evalBasisVec(1))
	emb.set("newcache", evalBasisVec(2))
	emb.set("removedsecret", evalBasisVec(3))
	emb.setObs("tool", "CacheConfig", "oldcache uses phpredis", evalBasisVec(10))
	emb.setObs("tool", "CacheConfig", "newcache uses predis", evalBasisVec(11))
	emb.setObs("tool", "CacheConfig", "removedsecret token rotated", evalBasisVec(12))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evaltemp", []entity.EntityInput{
		{Name: "CacheConfig", Type: "tool", Observations: []string{"oldcache uses phpredis", "removedsecret token rotated"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, newID, err := h.mem.SupersedeObservation(ctx, "evaltemp", "CacheConfig", "oldcache uses phpredis", "newcache uses predis", nil, entity.Attribution{})
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if err := h.mem.DeleteObservationByContent(ctx, "evaltemp", "CacheConfig", "removedsecret token rotated"); err != nil {
		t.Fatalf("soft-delete: %v", err)
	}

	// Default Search hides superseded and soft-deleted rows.
	defOld, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evaltemp", Query: "oldcache"})
	if err != nil {
		t.Fatalf("default search oldcache: %v", err)
	}
	if len(defOld) != 0 {
		t.Fatalf("default search oldcache = %+v, want empty", defOld)
	}

	// IncludeHistorical=true returns oldcache in HistoricalObservations, active newcache in Observations.
	histOld, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:           "evaltemp",
		Query:             "oldcache",
		IncludeHistorical: true,
	})
	if err != nil {
		t.Fatalf("historical search oldcache: %v", err)
	}
	if len(histOld) != 1 || histOld[0].Name != "CacheConfig" {
		t.Fatalf("historical search = %+v, want [CacheConfig]", histOld)
	}
	if len(histOld[0].Observations) != 1 || histOld[0].Observations[0] != "newcache uses predis" {
		t.Errorf("Observations = %#v, want [newcache uses predis]", histOld[0].Observations)
	}
	if len(histOld[0].HistoricalObservations) != 1 {
		t.Fatalf("HistoricalObservations = %+v, want 1 entry", histOld[0].HistoricalObservations)
	}
	ho := histOld[0].HistoricalObservations[0]
	if ho.Content != "oldcache uses phpredis" || ho.ValidFrom == "" || ho.ValidUntil == "" || ho.SupersededBy == nil || *ho.SupersededBy != newID {
		t.Errorf("HistoricalObservations[0] = %+v, want content=oldcache uses phpredis, non-empty bounds, SupersededBy=%d", ho, newID)
	}

	// Soft-deleted row stays hidden even with IncludeHistorical=true.
	histDel, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:           "evaltemp",
		Query:             "removedsecret",
		IncludeHistorical: true,
	})
	if err != nil {
		t.Fatalf("historical search removedsecret: %v", err)
	}
	if len(histDel) != 0 {
		t.Errorf("soft-deleted row returned with IncludeHistorical: %+v", histDel)
	}

	// TouchAccessed must be skipped when IncludeHistorical=true.
	var la *string
	if err := h.pool.QueryRow(ctx,
		`SELECT to_char(last_accessed_at, 'YYYY-MM-DD') FROM memory_entities WHERE project_id='evaltemp' AND name='CacheConfig'`,
	).Scan(&la); err != nil {
		t.Fatalf("check last_accessed_at: %v", err)
	}
	if la != nil {
		t.Errorf("last_accessed_at = %q after IncludeHistorical search, want NULL", *la)
	}

	// ReadGraph, Export, and GetEntityDetail expose only the active observation.
	graph, err := h.mem.ReadGraph(ctx, "evaltemp")
	if err != nil {
		t.Fatalf("ReadGraph: %v", err)
	}
	if len(graph.Entities) != 1 || len(graph.Entities[0].Observations) != 1 || graph.Entities[0].Observations[0] != "newcache uses predis" {
		t.Errorf("ReadGraph entities = %+v, want single active observation", graph.Entities)
	}
	exp, err := h.mem.Export(ctx, "evaltemp")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(exp.Entities) != 1 || len(exp.Entities[0].Observations) != 1 || exp.Entities[0].Observations[0] != "newcache uses predis" {
		t.Errorf("Export entities = %+v, want single active observation", exp.Entities)
	}
	detail, err := h.stats.GetEntityDetail(ctx, "evaltemp", "CacheConfig")
	if err != nil {
		t.Fatalf("GetEntityDetail: %v", err)
	}
	if len(detail.Observations) != 1 || detail.Observations[0].Content != "newcache uses predis" {
		t.Errorf("GetEntityDetail observations = %+v, want single active observation", detail.Observations)
	}

	emb.assertAllMapped(t)
}

// TestEvalOneHopGraphExpansion verifies ExpandHops=1 returns up to 3 same-project
// neighbors excluding primaries and checkpoints (with <= 3 active obs each), and
// ExpandHops=0 omits RelatedEntities in both Go struct and JSON output.
func TestEvalOneHopGraphExpansion(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("corehub", evalBasisVec(1))
	emb.setObs("project", "HubA", "corehub primary gateway", evalBasisVec(10))
	emb.setObs("project", "HubB", "corehub peer gateway", evalBasisVec(11))
	emb.setObs("tool", "Neighbor1", "obs1", evalBasisVec(12))
	emb.setObs("tool", "Neighbor1", "obs2", evalBasisVec(13))
	emb.setObs("tool", "Neighbor1", "obs3", evalBasisVec(14))
	emb.setObs("tool", "Neighbor1", "obs4", evalBasisVec(15))
	emb.setObs("tool", "Neighbor2", "incoming neighbor obs", evalBasisVec(16))
	emb.setObs("tool", "Neighbor3", "third neighbor obs", evalBasisVec(17))
	emb.setObs("tool", "Neighbor4", "fourth neighbor obs", evalBasisVec(18))
	emb.setObs("tool", "OtherProjNeighbor", "cross project obs", evalBasisVec(19))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalhop", []entity.EntityInput{
		{Name: "HubA", Type: "project", Observations: []string{"corehub primary gateway"}},
		{Name: "HubB", Type: "project", Observations: []string{"corehub peer gateway"}},
		{Name: "Neighbor1", Type: "tool", Observations: []string{"obs1", "obs2", "obs3", "obs4"}},
		{Name: "Neighbor2", Type: "tool", Observations: []string{"incoming neighbor obs"}},
		{Name: "Neighbor3", Type: "tool", Observations: []string{"third neighbor obs"}},
		{Name: "Neighbor4", Type: "tool", Observations: []string{"fourth neighbor obs"}},
		{Name: "evalhop:checkpoint:active", Type: "checkpoint", Observations: []string{"checkpoint obs"}},
		{Name: "evalhop:checkpoint:trail", Type: "checkpoint_trail", Observations: []string{"trail obs"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}
	if _, err := h.mem.CreateEntities(ctx, "otherhop", []entity.EntityInput{
		{Name: "OtherProjNeighbor", Type: "tool", Observations: []string{"cross project obs"}},
	}); err != nil {
		t.Fatalf("create cross-project entity: %v", err)
	}
	if _, err := h.mem.CreateRelations(ctx, "evalhop", []entity.RelationInput{
		{From: "HubA", To: "HubB", RelationType: "PEERS_WITH"},
		{From: "HubA", To: "evalhop:checkpoint:active", RelationType: "HAS_CHECKPOINT"},
		{From: "HubA", To: "evalhop:checkpoint:trail", RelationType: "HAS_TRAIL"},
		{From: "HubA", To: "Neighbor1", RelationType: "USES"},
		{From: "Neighbor2", To: "HubA", RelationType: "FEEDS"},
		{From: "HubA", To: "Neighbor3", RelationType: "USES"},
		{From: "HubA", To: "Neighbor4", RelationType: "USES"},
	}); err != nil {
		t.Fatalf("create relations: %v", err)
	}
	// Insert a cross-project relation directly to confirm hydrateNeighbors respects project_id.
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO memory_relations (from_entity_id, to_entity_id, relation_type)
		SELECT fe.id, te.id, 'LEAKS_TO'
		FROM memory_entities fe, memory_entities te
		WHERE fe.project_id = 'evalhop' AND fe.name = 'HubA'
		  AND te.project_id = 'otherhop' AND te.name = 'OtherProjNeighbor'
	`); err != nil {
		t.Fatalf("insert cross-project relation: %v", err)
	}

	// ExpandHops=0 omits RelatedEntities both in memory and serialized JSON.
	noHop, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalhop", Query: "corehub", ExpandHops: 0})
	if err != nil {
		t.Fatalf("ExpandHops=0 search: %v", err)
	}
	if len(noHop) != 2 {
		t.Fatalf("ExpandHops=0 hits = %+v, want 2", noHop)
	}
	for _, r := range noHop {
		if len(r.RelatedEntities) != 0 {
			t.Errorf("ExpandHops=0 returned RelatedEntities for %s: %+v", r.Name, r.RelatedEntities)
		}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal SearchResult: %v", err)
		}
		if strings.Contains(string(raw), `"relatedEntities"`) {
			t.Errorf("ExpandHops=0 JSON unexpectedly included relatedEntities: %s", raw)
		}
	}

	// ExpandHops=1 returns max 3 neighbors, excluding HubB, checkpoints, and cross-project node.
	withHop, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalhop", Query: "corehub", ExpandHops: 1})
	if err != nil {
		t.Fatalf("ExpandHops=1 search: %v", err)
	}
	emb.assertAllMapped(t)

	var hubA *entity.SearchResult
	for i := range withHop {
		if withHop[i].Name == "HubA" {
			hubA = &withHop[i]
		}
	}
	if hubA == nil {
		t.Fatalf("HubA not found in %+v", withHop)
	}
	if len(hubA.RelatedEntities) != 3 {
		t.Fatalf("HubA RelatedEntities len = %d (%+v), want 3", len(hubA.RelatedEntities), hubA.RelatedEntities)
	}
	for _, rel := range hubA.RelatedEntities {
		if rel.Name == "HubB" || rel.Name == "evalhop:checkpoint:active" || rel.Name == "evalhop:checkpoint:trail" || rel.Name == "OtherProjNeighbor" {
			t.Errorf("unexpected neighbor %q in RelatedEntities", rel.Name)
		}
		if !strings.Contains(rel.Relation, " --") || !strings.Contains(rel.Relation, "--> ") {
			t.Errorf("malformed relation string %q", rel.Relation)
		}
		if len(rel.Observations) > 3 {
			t.Errorf("neighbor %s returned %d observations, want <= 3", rel.Name, len(rel.Observations))
		}
	}
}

// TestEvalMiniCorpusBenchmark runs a curated 10-query benchmark across a
// 10-entity realistic developer memory corpus using bge-m3-like cosine
// similarities (0.82 true match, 0.32 noise, 0.0 orthogonal) and asserts
// Recall@3 == 1.0 and MRR >= 0.85.
func TestEvalMiniCorpusBenchmark(t *testing.T) {
	type evalCase struct {
		name  string
		query string
		want  string
		axis  int
	}

	corpus := []entity.EntityInput{
		{
			Name: "PostgresNotes",
			Type: "concept",
			Observations: []string{
				"config pg_hba.conf file controls client auth",
				"uses embedded_postgres at 55432 for integration tests",
			},
		},
		{
			Name: "MIS-APAR",
			Type: "project",
			Observations: []string{
				"fire extinguisher inspection SaaS on Coolify",
			},
		},
		{
			Name: "ArabikidsAdmin",
			Type: "project",
			Observations: []string{
				"uses predis pure-PHP redis client",
				"deployed via nixpacks on Coolify VPS",
			},
		},
		{
			Name: "WebhookRouter",
			Type: "project",
			Observations: []string{
				"routes Xendit and Midtrans callbacks by order_id prefix",
			},
		},
		{
			Name: "SekoolahAPI",
			Type: "project",
			Observations: []string{
				"serves Sekoolah.id mobile clients over REST",
			},
		},
		{
			Name: "CoolifyVPS",
			Type: "place",
			Observations: []string{
				"coolify traefik reverse proxy handles TLS termination",
			},
		},
		{
			Name: "RedisDecision",
			Type: "decision",
			Observations: []string{
				"choose pure php redis driver because ext-redis absent in image",
			},
		},
		{
			Name: "TimescaleGPS",
			Type: "tool",
			Observations: []string{
				"hypertables store vehicle telemetry with compression policy",
			},
		},
		{
			Name: "OllamaBGE",
			Type: "tool",
			Observations: []string{
				"bge-m3 produces 1024-dim embeddings on CPU",
			},
		},
		{
			Name: "evalbench:checkpoint:active",
			Type: "checkpoint",
			Observations: []string{
				"payment callback routing gateway postgres auth checkpoint",
			},
		},
	}

	cases := []evalCase{
		{name: "semantic_auth_paraphrase", query: "database host authentication configuration", want: "PostgresNotes", axis: 1},
		{name: "cross_field_exact", query: "PostgresNotes pg_hba", want: "PostgresNotes", axis: 2},
		{name: "hyphen_underscore_id", query: "embedded-postgres", want: "PostgresNotes", axis: 3},
		{name: "dotted_identifier", query: "Sekoolah.id", want: "SekoolahAPI", axis: 4},
		{name: "exact_entity_name", query: "MIS-APAR", want: "MIS-APAR", axis: 5},
		{name: "cross_obs_and", query: "predis nixpacks", want: "ArabikidsAdmin", axis: 6},
		{name: "multi_word_or_fallback", query: "traefik coolify missingtoken", want: "CoolifyVPS", axis: 7},
		{name: "trigram_typo", query: "WebhokRouter", want: "WebhookRouter", axis: 8},
		{name: "semantic_webhook_noise", query: "payment callback routing gateway", want: "WebhookRouter", axis: 9},
		{name: "evergreen_semantic_decision", query: "why select php redis client without extension", want: "RedisDecision", axis: 10},
	}

	emb := newEvalEmbedder()
	for _, tc := range cases {
		emb.set(tc.query, evalBasisVec(tc.axis))
	}

	// Default every non-checkpoint observation to an orthogonal axis, then override
	// specific semantic matches (0.82) and background noise (0.32).
	orth := 300
	for _, ent := range corpus {
		if gateway.IsInternalCheckpointType(ent.Type) {
			continue
		}
		for _, obs := range ent.Observations {
			emb.setObs(ent.Type, ent.Name, obs, evalBasisVec(orth))
			orth++
		}
	}
	// Realistic true semantic matches (0.82) for paraphrase queries.
	emb.setObs("concept", "PostgresNotes", "config pg_hba.conf file controls client auth", evalCosVec(1, 501, evalTrueSim))
	emb.setObs("project", "WebhookRouter", "routes Xendit and Midtrans callbacks by order_id prefix", evalCosVec(9, 502, evalTrueSim))
	emb.setObs("decision", "RedisDecision", "choose pure php redis driver because ext-redis absent in image", evalCosVec(10, 503, evalTrueSim))
	// Unrelated background noise (0.32 < 0.42) that would pollute weak thresholds.
	emb.setObs("tool", "TimescaleGPS", "hypertables store vehicle telemetry with compression policy", evalCosVec(9, 601, evalNoiseSim))
	emb.setObs("tool", "OllamaBGE", "bge-m3 produces 1024-dim embeddings on CPU", evalCosVec(1, 602, evalNoiseSim))
	emb.setObs("project", "MIS-APAR", "fire extinguisher inspection SaaS on Coolify", evalCosVec(10, 603, evalNoiseSim))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalbench", corpus); err != nil {
		t.Fatalf("create corpus: %v", err)
	}
	// Make RedisDecision a 120-day-old evergreen decision so case 10 also exercises recency retention.
	if _, err := h.pool.Exec(ctx, `
		UPDATE memory_entities
		SET created_at = now() - interval '120 days',
		    last_accessed_at = now() - interval '120 days'
		WHERE project_id = 'evalbench' AND name = 'RedisDecision'
	`); err != nil {
		t.Fatalf("backdate RedisDecision: %v", err)
	}

	hitsInTop3 := 0
	rrSum := 0.0
	for _, tc := range cases {
		hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "evalbench", Query: tc.query, Limit: 5})
		if err != nil {
			t.Fatalf("case %s (%q): %v", tc.name, tc.query, err)
		}
		rank := 0
		names := make([]string, len(hits))
		for i, r := range hits {
			names[i] = r.Name
			if r.Name == tc.want && rank == 0 {
				rank = i + 1
			}
		}
		if rank >= 1 && rank <= 3 {
			hitsInTop3++
		}
		if rank > 0 {
			rrSum += 1.0 / float64(rank)
		}
		t.Logf("eval case=%s query=%q want=%s rank=%d got=%v", tc.name, tc.query, tc.want, rank, names)
	}
	emb.assertAllMapped(t)

	recallAt3 := float64(hitsInTop3) / float64(len(cases))
	mrr := rrSum / float64(len(cases))
	t.Logf("eval metrics: queries=%d Recall@3=%.4f MRR=%.4f", len(cases), recallAt3, mrr)

	if recallAt3 != 1.0 {
		t.Errorf("Recall@3 = %.4f, want 1.0000", recallAt3)
	}
	if mrr < 0.85 {
		t.Errorf("MRR = %.4f, want >= 0.8500", mrr)
	}
}

// TestEvalExplainHybridPlanSanity verifies required indexes exist,
// hnsw.iterative_scan is supported and configurable on pgvector 0.8+,
// EXPLAIN succeeds for the hybrid search query shape, and the planner can use
// HNSW + GIN FTS + trigram indexes when sequential scans are disabled.
func TestEvalExplainHybridPlanSanity(t *testing.T) {
	emb := newEvalEmbedder()
	emb.set("pg_hba auth", evalBasisVec(1))
	emb.setObs("concept", "PostgresNotes", "config pg_hba.conf file controls auth", evalCosVec(1, 100, evalTrueSim))
	emb.setObs("concept", "OtherNote", "unrelated note body", evalBasisVec(101))

	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "evalexplain", []entity.EntityInput{
		{Name: "PostgresNotes", Type: "concept", Observations: []string{"config pg_hba.conf file controls auth"}},
		{Name: "OtherNote", Type: "concept", Observations: []string{"unrelated note body"}},
	}); err != nil {
		t.Fatalf("create entities: %v", err)
	}
	emb.assertAllMapped(t)

	requiredIndexes := []string{
		"idx_observations_embedding_hnsw",
		"idx_observations_entity_id",
		"idx_observations_entity_active",
		"idx_entities_project_type_updated",
		"idx_entities_search_tsv",
		"idx_observations_content_tsv",
		"idx_entities_name_trgm_ops",
		"idx_observations_content_trgm_ops",
	}
	for _, idx := range requiredIndexes {
		var exists bool
		if err := h.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE indexname = $1)`, idx,
		).Scan(&exists); err != nil {
			t.Fatalf("check index %s: %v", idx, err)
		}
		if !exists {
			t.Errorf("required index %q missing", idx)
		}
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Load pgvector shared library before querying pg_settings for hnsw.* GUCs.
	var dummy string
	if err := tx.QueryRow(ctx, `SELECT '[0]'::vector::text`).Scan(&dummy); err != nil {
		t.Fatalf("load pgvector: %v", err)
	}
	var hasIterativeScan bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_settings WHERE name = 'hnsw.iterative_scan')`).Scan(&hasIterativeScan); err != nil {
		t.Fatalf("check hnsw.iterative_scan setting: %v", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL pg_trgm.similarity_threshold = 0.35`); err != nil {
		t.Fatalf("set pg_trgm.similarity_threshold: %v", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL hnsw.ef_search = 100`); err != nil {
		t.Fatalf("set hnsw.ef_search: %v", err)
	}
	if hasIterativeScan {
		if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = 'relaxed_order'`); err != nil {
			t.Fatalf("set hnsw.iterative_scan: %v", err)
		}
		t.Log("hnsw.iterative_scan = 'relaxed_order' supported and enabled")
	} else {
		t.Log("hnsw.iterative_scan not present on this pgvector build")
	}

	hybridExplainSQL := `
		EXPLAIN (FORMAT TEXT)
		WITH q_forms AS (
			SELECT websearch_to_tsquery('simple', $2) AS q_web,
			       plainto_tsquery('simple', regexp_replace($2, '\W+', ' ', 'g')) AS q_norm,
			       CASE WHEN $7 <> '' THEN to_tsquery('simple', $7) ELSE NULL::tsquery END AS q_or
		),
		lex_entity_ids AS (
			SELECT id
			FROM (
				SELECT e.id, 0 AS prio
				FROM memory_entities e
				CROSS JOIN q_forms qf
				WHERE ($1 = '' OR e.project_id = $1)
				  AND (COALESCE(array_length($3::text[], 1), 0) = 0 OR e.entity_type = ANY($3::text[]))
				  AND (COALESCE(array_length($4::text[], 1), 0) = 0 OR e.tags && $4::text[])
				  AND ($8::bool OR e.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
				  AND (
				      e.search_tsv @@ qf.q_web
				      OR e.search_tsv @@ qf.q_norm
				      OR (qf.q_or IS NOT NULL AND e.search_tsv @@ qf.q_or)
				      OR EXISTS (SELECT 1 FROM unnest($6::text[]) AS pat WHERE lower(e.name) LIKE pat ESCAPE '\')
				      OR (lower(e.name) % lower(btrim($2)) AND similarity(lower(e.name), lower(btrim($2))) >= 0.35)
				  )
				UNION ALL
				SELECT o.entity_id AS id, 1 AS prio
				FROM memory_observations o
				JOIN memory_entities e ON e.id = o.entity_id
				CROSS JOIN q_forms qf
				WHERE o.deleted_at IS NULL
				  AND ($9::bool OR o.valid_until IS NULL)
				  AND ($1 = '' OR e.project_id = $1)
				  AND (COALESCE(array_length($3::text[], 1), 0) = 0 OR e.entity_type = ANY($3::text[]))
				  AND (COALESCE(array_length($4::text[], 1), 0) = 0 OR e.tags && $4::text[])
				  AND ($8::bool OR e.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
				  AND (
				      o.content_tsv @@ qf.q_web
				      OR o.content_tsv @@ qf.q_norm
				      OR (qf.q_or IS NOT NULL AND o.content_tsv @@ qf.q_or)
				      OR EXISTS (SELECT 1 FROM unnest($6::text[]) AS pat WHERE lower(o.content) LIKE pat ESCAPE '\')
				  )
			) u
			GROUP BY id
			ORDER BY MIN(prio) ASC, id DESC
			LIMIT $10::int * 3
		),
		lex_docs AS (
			SELECT e.id, e.name,
			       coalesce(e.search_tsv, ''::tsvector) ||
			           setweight(to_tsvector('simple', coalesce(string_agg(o.content, ' '), '')), 'B') AS combined_tsv,
			       lower(e.name || ' ' || coalesce(string_agg(o.content, ' '), '')) AS combined_haystack
			FROM lex_entity_ids l
			JOIN memory_entities e ON e.id = l.id
			LEFT JOIN memory_observations o ON o.entity_id = e.id AND o.deleted_at IS NULL AND ($9::bool OR o.valid_until IS NULL)
			GROUP BY e.id, e.name, e.search_tsv
		),
		lex_scored AS (
			SELECT d.id,
			       GREATEST(
			           CASE
			               WHEN d.combined_tsv @@ qf.q_web OR d.combined_tsv @@ qf.q_norm
			                   THEN GREATEST(ts_rank(d.combined_tsv, qf.q_web), ts_rank(d.combined_tsv, qf.q_norm))
			               WHEN qf.q_or IS NOT NULL AND d.combined_tsv @@ qf.q_or
			                   THEN 0.35 * ts_rank(d.combined_tsv, qf.q_or)
			               ELSE 0.0
			           END,
			           CASE
			               WHEN COALESCE(array_length($5::text[], 1), 0) > 0
			                    AND NOT EXISTS (
			                        SELECT 1 FROM unnest($5::text[]) AS tok
			                        WHERE strpos(d.combined_haystack, tok) = 0
			                    )
			                   THEN 0.20
			               ELSE 0.0
			           END,
			           CASE
			               WHEN similarity(lower(d.name), lower(btrim($2))) >= 0.35
			                   THEN 0.15 * similarity(lower(d.name), lower(btrim($2)))
			               ELSE 0.0
			           END
			       ) AS lex_score
			FROM lex_docs d
			CROSS JOIN q_forms qf
		),
		lex_candidates AS (
			SELECT id, lex_score, ROW_NUMBER() OVER (ORDER BY lex_score DESC, id DESC) AS lex_rank
			FROM lex_scored
			WHERE lex_score > 0
			ORDER BY lex_score DESC, id DESC
			LIMIT $10::int
		),
		sem_raw AS (
			SELECT o.entity_id, 1 - (o.embedding <=> $12::vector) AS sim
			FROM memory_observations o
			JOIN memory_entities e ON e.id = o.entity_id
			WHERE o.embedding IS NOT NULL
			  AND o.deleted_at IS NULL
			  AND ($9::bool OR o.valid_until IS NULL)
			  AND ($1 = '' OR e.project_id = $1)
			  AND (COALESCE(array_length($3::text[], 1), 0) = 0 OR e.entity_type = ANY($3::text[]))
			  AND (COALESCE(array_length($4::text[], 1), 0) = 0 OR e.tags && $4::text[])
			  AND ($8::bool OR e.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
			ORDER BY o.embedding <=> $12::vector
			LIMIT $10::int * 3
		),
		sem_grouped AS (
			SELECT entity_id AS id, MAX(sim) AS sem_score
			FROM sem_raw
			WHERE sim >= $13::float8
			GROUP BY entity_id
		),
		sem_candidates AS (
			SELECT id, sem_score, ROW_NUMBER() OVER (ORDER BY sem_score DESC, id DESC) AS sem_rank
			FROM sem_grouped
			ORDER BY sem_score DESC, id DESC
			LIMIT $10::int
		),
		fused AS (
			SELECT COALESCE(l.id, s.id) AS id, l.lex_rank, s.sem_rank
			FROM lex_candidates l
			FULL OUTER JOIN sem_candidates s ON s.id = l.id
		)
		SELECT e.id,
		       e.name,
		       e.entity_type,
		       e.project_id,
		       COALESCE(avg(COALESCE(o.confidence, 1.0)), 1.0) AS avg_conf,
		       (
		           (
		               COALESCE(1.0 / (60.0 + f.lex_rank), 0.0) +
		               COALESCE(1.0 / (60.0 + f.sem_rank), 0.0) +
		               CASE WHEN lower(e.name) = lower(btrim($2)) THEN 0.035 ELSE 0.0 END
		           )
		           * COALESCE(avg(COALESCE(o.confidence, 1.0)), 1.0)
		           * (0.75 + 0.25 * exp(-GREATEST(0.0, extract(epoch FROM (now() - coalesce(e.last_accessed_at, e.created_at)))) / (90 * 86400.0)))
		       ) AS final_score
		FROM fused f
		JOIN memory_entities e ON e.id = f.id
		LEFT JOIN memory_observations o
		    ON o.entity_id = e.id
		   AND o.deleted_at IS NULL
		   AND o.valid_until IS NULL
		GROUP BY e.id, e.name, e.entity_type, e.project_id, e.last_accessed_at, e.created_at, f.lex_rank, f.sem_rank
		ORDER BY final_score DESC, e.id DESC
		LIMIT $11::int`

	queryVec := evalVecLiteral(evalBasisVec(1))
	rows, err := tx.Query(ctx, hybridExplainSQL,
		"evalexplain",
		"pg_hba auth",
		[]string(nil),
		[]string(nil),
		[]string{"pg_hba", "auth"},
		[]string{`%pg\_hba%`, `%auth%`},
		"pg | hba | auth",
		false,
		false,
		40,
		20,
		queryVec,
		0.42,
	)
	if err != nil {
		t.Fatalf("EXPLAIN hybrid query: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scan EXPLAIN line: %v", err)
		}
		planLines = append(planLines, line)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("EXPLAIN rows.Err: %v", err)
	}
	rows.Close()
	if len(planLines) == 0 {
		t.Fatal("EXPLAIN hybrid query returned empty plan")
	}
	t.Logf("hybrid EXPLAIN plan (%d lines):\n%s", len(planLines), strings.Join(planLines, "\n"))

	// Force index usage to confirm each specialized index is planner-eligible.
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("disable seqscan: %v", err)
	}
	indexChecks := []struct {
		name      string
		wantIndex string
		sql       string
		args      []any
	}{
		{
			name:      "hnsw_vector",
			wantIndex: "idx_observations_embedding_hnsw",
			sql:       `EXPLAIN (FORMAT TEXT) SELECT entity_id FROM memory_observations WHERE embedding IS NOT NULL ORDER BY embedding <=> $1::vector LIMIT 120`,
			args:      []any{queryVec},
		},
		{
			name:      "entities_fts",
			wantIndex: "idx_entities_search_tsv",
			sql:       `EXPLAIN (FORMAT TEXT) SELECT id FROM memory_entities WHERE search_tsv @@ websearch_to_tsquery('simple', 'PostgresNotes')`,
		},
		{
			name:      "observations_fts",
			wantIndex: "idx_observations_content_tsv",
			sql:       `EXPLAIN (FORMAT TEXT) SELECT entity_id FROM memory_observations WHERE content_tsv @@ websearch_to_tsquery('simple', 'auth')`,
		},
		{
			name:      "entities_trgm",
			wantIndex: "idx_entities_name_trgm_ops",
			sql:       `EXPLAIN (FORMAT TEXT) SELECT id FROM memory_entities WHERE lower(name) % lower('PostgrsNotes')`,
		},
		{
			name:      "observations_trgm_like",
			wantIndex: "idx_observations_content_trgm_ops",
			sql:       `EXPLAIN (FORMAT TEXT) SELECT entity_id FROM memory_observations WHERE lower(content) LIKE '%pg\_hba%' ESCAPE '\'`,
		},
	}
	for _, chk := range indexChecks {
		r, err := tx.Query(ctx, chk.sql, chk.args...)
		if err != nil {
			t.Fatalf("EXPLAIN %s: %v", chk.name, err)
		}
		var lines []string
		for r.Next() {
			var line string
			if err := r.Scan(&line); err != nil {
				r.Close()
				t.Fatalf("scan EXPLAIN %s: %v", chk.name, err)
			}
			lines = append(lines, line)
		}
		if err := r.Err(); err != nil {
			r.Close()
			t.Fatalf("EXPLAIN %s rows.Err: %v", chk.name, err)
		}
		r.Close()
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, chk.wantIndex) {
			t.Errorf("EXPLAIN %s did not use %s:\n%s", chk.name, chk.wantIndex, joined)
		} else {
			t.Logf("EXPLAIN %s verified index %s", chk.name, chk.wantIndex)
		}
	}
}
