// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package usecase

import (
	"context"
	"math"
	"testing"

	"mcp-memory-server/internal/entity"
	"mcp-memory-server/internal/gateway"
)

// orthogonalEmbedder returns mutually orthogonal unit vectors for query texts
// vs stored texts, so semantic similarity is always 0 (< 0.2 threshold) and
// hybrid search must rely on its lexical path to match.
type orthogonalEmbedder struct {
	queryTexts map[string]bool
}

func (e orthogonalEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, gateway.EmbeddingDim)
		if e.queryTexts[t] {
			v[1] = 1
		} else {
			v[0] = 1
		}
		out[i] = v
	}
	return out, nil
}

// TestSearchIdentifierForms covers identifier-style queries whose lexemes do
// not round-trip through to_tsvector tokenization: suffixed terms ("pg_hba" vs
// stored "pg_hba.conf"), hyphen/underscore variants ("embedded-postgres" vs
// stored "embedded_postgres"), and dotted names ("Sekoolah.id").
func TestSearchIdentifierForms(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()

	seed := []entity.EntityInput{{
		Name: "PostgresNotes",
		Type: "concept",
		Observations: []string{
			"config pg_hba.conf file controls auth",
			"uses embedded_postgres at 55432 for tests",
			"entity Sekoolah.id done",
		},
	}}
	if _, err := h.mem.CreateEntities(ctx, "ftsproj", seed); err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, q := range []string{"pg_hba", "embedded-postgres", "55432", "Sekoolah.id"} {
		hits, err := h.mem.Search(ctx, "ftsproj", q, 10)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		if len(hits) != 1 || hits[0].Name != "PostgresNotes" {
			t.Errorf("search %q = %+v, want single hit PostgresNotes", q, hits)
		}
	}
}

// TestSearchIdentifierFormsHybrid runs the same identifier matrix through the
// hybrid path (embedder present) with semantic similarity pinned to 0, proving
// the lexical matcher inside hybrid search handles identifier forms too.
func TestSearchIdentifierFormsHybrid(t *testing.T) {
	queries := []string{"pg_hba", "embedded-postgres", "55432", "Sekoolah.id"}
	qset := map[string]bool{}
	for _, q := range queries {
		qset[q] = true
	}
	h := newTestHarnessWithEmbedder(t, orthogonalEmbedder{queryTexts: qset})
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "ftsproj", []entity.EntityInput{{
		Name: "PostgresNotes",
		Type: "concept",
		Observations: []string{
			"config pg_hba.conf file controls auth",
			"uses embedded_postgres at 55432 for tests",
			"entity Sekoolah.id done",
		},
	}}); err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, q := range queries {
		hits, err := h.mem.Search(ctx, "ftsproj", q, 10)
		if err != nil {
			t.Fatalf("hybrid search %q: %v", q, err)
		}
		if len(hits) != 1 || hits[0].Name != "PostgresNotes" {
			t.Errorf("hybrid search %q = %+v, want single hit PostgresNotes", q, hits)
		}
	}
}

// TestSearchCrossProject covers the silent defaultProject fallback: a blank
// project must search all namespaces and tag every hit with its project, while
// an explicit project keeps scoping. No hits yields an empty slice, not nil.
func TestSearchCrossProject(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "nsA", []entity.EntityInput{
		{Name: "Alpha", Type: "concept", Observations: []string{"mentions watermarking"}},
	}); err != nil {
		t.Fatalf("create nsA: %v", err)
	}
	if _, err := h.mem.CreateEntities(ctx, "nsB", []entity.EntityInput{
		{Name: "Beta", Type: "concept", Observations: []string{"mentions watermarking"}},
	}); err != nil {
		t.Fatalf("create nsB: %v", err)
	}

	all, err := h.mem.Search(ctx, "", "watermarking", 10)
	if err != nil {
		t.Fatalf("search all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("search all = %+v, want 2 hits (nsA + nsB)", all)
	}
	gotProjects := map[string]string{}
	for _, r := range all {
		gotProjects[r.Name] = r.Project
	}
	if gotProjects["Alpha"] != "nsA" || gotProjects["Beta"] != "nsB" {
		t.Errorf("project tags = %v, want Alpha->nsA, Beta->nsB", gotProjects)
	}

	scoped, err := h.mem.Search(ctx, "nsA", "watermarking", 10)
	if err != nil {
		t.Fatalf("search nsA: %v", err)
	}
	if len(scoped) != 1 || scoped[0].Name != "Alpha" || scoped[0].Project != "nsA" {
		t.Errorf("search nsA = %+v, want single hit Alpha in nsA", scoped)
	}

	miss, err := h.mem.Search(ctx, "nsC", "watermarking", 10)
	if err != nil {
		t.Fatalf("search nsC: %v", err)
	}
	if miss == nil || len(miss) != 0 {
		t.Errorf("search nsC = %#v, want empty non-nil slice", miss)
	}
}

// TestSearchEmptyAndPunctuationQueries verifies empty, whitespace-only, and
// punctuation-only queries return non-nil empty slices without error in both
// lexical and hybrid modes.
func TestSearchEmptyAndPunctuationQueries(t *testing.T) {
	queries := []string{"", "   ", "---"}
	qset := map[string]bool{}
	for _, q := range queries {
		qset[q] = true
	}

	for _, tc := range []struct {
		name string
		emb  gateway.Embedder
	}{
		{"lexical", nil},
		{"hybrid", orthogonalEmbedder{queryTexts: qset}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarnessWithEmbedder(t, tc.emb)
			defer h.close()
			ctx := context.Background()

			if _, err := h.mem.CreateEntities(ctx, "emptyproj", []entity.EntityInput{
				{Name: "Sample", Type: "concept", Observations: []string{"regular text note"}},
			}); err != nil {
				t.Fatalf("create: %v", err)
			}

			for _, q := range queries {
				hits, err := h.mem.Search(ctx, "emptyproj", q, 10)
				if err != nil {
					t.Fatalf("%s search %q: %v", tc.name, q, err)
				}
				if hits == nil || len(hits) != 0 {
					t.Errorf("%s search %q = %#v, want empty non-nil slice", tc.name, q, hits)
				}
			}
		})
	}
}

// TestSearchWildcardIdentifiers verifies LIKE metacharacters ('_', '%') are
// escaped so identifier queries match literally rather than as SQL wildcards.
func TestSearchWildcardIdentifiers(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "wildproj", []entity.EntityInput{
		{Name: "DecoyEntity", Type: "concept", Observations: []string{"contains pgXhba, 1000, and aXb"}},
		{Name: "ExactEntity", Type: "concept", Observations: []string{`contains pg_hba.conf, 100% coverage, and a\b path`}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, q := range []string{"pg_hba", "100%", `a\b`} {
		hits, err := h.mem.Search(ctx, "wildproj", q, 10)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		if len(hits) != 1 || hits[0].Name != "ExactEntity" {
			t.Errorf("search %q = %+v, want only ExactEntity", q, hits)
		}
	}
}

// controlledVecEmbedder returns explicit unit vectors keyed by exact input text.
type controlledVecEmbedder struct {
	vecs map[string][]float32
}

func (e controlledVecEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if v, ok := e.vecs[t]; ok {
			out[i] = v
			continue
		}
		v := make([]float32, gateway.EmbeddingDim)
		v[0] = 1
		out[i] = v
	}
	return out, nil
}

func unitVec(x, y float32) []float32 {
	v := make([]float32, gateway.EmbeddingDim)
	v[0] = x
	v[1] = y
	return v
}

// TestSearchWithOptionsHistoricalAndTouch verifies superseded facts stay out of
// Observations, surface in HistoricalObservations only when IncludeHistorical is
// true, soft-deleted facts stay hidden in both, and IncludeHistorical skips
// TouchAccessed.
func TestSearchWithOptionsHistoricalAndTouch(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "histopt", []entity.EntityInput{
		{
			Name:         "PortConfig",
			Type:         "concept",
			Observations: []string{"legacyport 5432", "deletedfact secret"},
			Confidences:  []float64{0.2, 0.9},
		},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	activeConf := 0.8
	if _, _, err := h.mem.SupersedeObservation(ctx, "histopt", "PortConfig", "legacyport 5432", "currentport 5433", &activeConf, entity.Attribution{}); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if err := h.mem.DeleteObservationByContent(ctx, "histopt", "PortConfig", "deletedfact secret"); err != nil {
		t.Fatalf("soft-delete: %v", err)
	}

	defHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "histopt", Query: "legacyport"})
	if err != nil {
		t.Fatalf("default search legacyport: %v", err)
	}
	if len(defHits) != 0 {
		t.Fatalf("default search returned superseded entity: %+v", defHits)
	}

	histHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:           "histopt",
		Query:             "legacyport",
		IncludeHistorical: true,
	})
	if err != nil {
		t.Fatalf("historical search: %v", err)
	}
	if len(histHits) != 1 || histHits[0].Name != "PortConfig" {
		t.Fatalf("historical search = %+v, want PortConfig", histHits)
	}
	if len(histHits[0].Observations) != 1 || histHits[0].Observations[0] != "currentport 5433" {
		t.Errorf("active Observations = %+v, want [currentport 5433]", histHits[0].Observations)
	}
	if len(histHits[0].HistoricalObservations) != 1 || histHits[0].HistoricalObservations[0].Content != "legacyport 5432" || histHits[0].HistoricalObservations[0].SupersededBy == nil {
		t.Errorf("HistoricalObservations = %+v, want legacyport 5432 with SupersededBy", histHits[0].HistoricalObservations)
	}

	var la *string
	if err := h.pool.QueryRow(ctx, `SELECT to_char(last_accessed_at, 'YYYY-MM-DD') FROM memory_entities WHERE project_id='histopt' AND name='PortConfig'`).Scan(&la); err != nil {
		t.Fatalf("check last_accessed_at: %v", err)
	}
	if la != nil {
		t.Errorf("last_accessed_at = %q after IncludeHistorical search, want NULL", *la)
	}

	// Regression check: Confidence and Score must reflect active observations only
	// even when IncludeHistorical is true and a superseded observation has different confidence.
	histActiveHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:           "histopt",
		Query:             "currentport",
		IncludeHistorical: true,
	})
	if err != nil {
		t.Fatalf("historical active search: %v", err)
	}
	defActiveHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:           "histopt",
		Query:             "currentport",
		IncludeHistorical: false,
	})
	if err != nil {
		t.Fatalf("default active search: %v", err)
	}
	if len(histActiveHits) != 1 || len(defActiveHits) != 1 {
		t.Fatalf("active search hits len = (%d, %d), want (1, 1)", len(histActiveHits), len(defActiveHits))
	}
	if histActiveHits[0].Confidence == nil || defActiveHits[0].Confidence == nil {
		t.Fatalf("Confidence = (%v, %v), want non-nil 0.8", histActiveHits[0].Confidence, defActiveHits[0].Confidence)
	}
	if *histActiveHits[0].Confidence != *defActiveHits[0].Confidence || math.Abs(*histActiveHits[0].Confidence-activeConf) > 1e-6 {
		t.Errorf("Confidence = (%.9f, %.9f), want both %.9f (active only)", *histActiveHits[0].Confidence, *defActiveHits[0].Confidence, activeConf)
	}
	if histActiveHits[0].Score == nil || defActiveHits[0].Score == nil || math.Abs(*histActiveHits[0].Score-*defActiveHits[0].Score) > 1e-6 {
		t.Errorf("Score mismatch between IncludeHistorical true/false: %v vs %v", histActiveHits[0].Score, defActiveHits[0].Score)
	}

	delHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:           "histopt",
		Query:             "deletedfact",
		IncludeHistorical: true,
	})
	if err != nil {
		t.Fatalf("search deletedfact: %v", err)
	}
	if len(delHits) != 0 {
		t.Errorf("deletedfact returned with IncludeHistorical: %+v", delHits)
	}
}

// TestSearchWithOptionsExpandHopsAndCheckpoints verifies 1-hop expansion caps,
// primary/checkpoint exclusion, edge deduplication, and checkpoint opt-in.
func TestSearchWithOptionsExpandHopsAndCheckpoints(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "hopproj", []entity.EntityInput{
		{Name: "Hub", Type: "project", Observations: []string{"hubneedle core service"}},
		{Name: "PeerPrimary", Type: "project", Observations: []string{"hubneedle peer service"}},
		{Name: "N1", Type: "tool", Observations: []string{"o1", "o2", "o3", "o4"}},
		{Name: "N2", Type: "tool", Observations: []string{"n2 obs"}},
		{Name: "N3", Type: "tool", Observations: []string{"n3 obs"}},
		{Name: "N4", Type: "tool", Observations: []string{"n4 obs"}},
		{Name: "CP", Type: "checkpoint", Observations: []string{"hubneedle checkpoint state"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := h.mem.CreateRelations(ctx, "hopproj", []entity.RelationInput{
		{From: "Hub", To: "PeerPrimary", RelationType: "USES"},
		{From: "Hub", To: "CP", RelationType: "TRACKED_BY"},
		{From: "Hub", To: "N1", RelationType: "USES"},
		{From: "Hub", To: "N1", RelationType: "DEPENDS_ON"},
		{From: "N2", To: "Hub", RelationType: "SUPPORTS"},
		{From: "Hub", To: "N3", RelationType: "USES"},
		{From: "Hub", To: "N4", RelationType: "USES"},
	}); err != nil {
		t.Fatalf("relations: %v", err)
	}

	// Default excludes checkpoint and omits relatedEntities when ExpandHops=0.
	defHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{Project: "hopproj", Query: "hubneedle"})
	if err != nil {
		t.Fatalf("default search: %v", err)
	}
	if len(defHits) != 2 {
		t.Fatalf("default hits = %+v, want 2 (excluding checkpoint CP)", defHits)
	}
	for _, hit := range defHits {
		if len(hit.RelatedEntities) != 0 {
			t.Errorf("ExpandHops=0 returned RelatedEntities for %s: %+v", hit.Name, hit.RelatedEntities)
		}
	}

	// ExpandHops=1 caps neighbors at 3, excludes primary PeerPrimary and checkpoint CP,
	// deduplicates parallel edges to N1, and caps N1 observations at 3.
	hopHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:    "hopproj",
		Query:      "hubneedle",
		ExpandHops: 1,
	})
	if err != nil {
		t.Fatalf("hop search: %v", err)
	}
	var hub *entity.SearchResult
	for i := range hopHits {
		if hopHits[i].Name == "Hub" {
			hub = &hopHits[i]
		}
	}
	if hub == nil {
		t.Fatalf("Hub not found in %+v", hopHits)
	}
	if len(hub.RelatedEntities) != 3 {
		t.Fatalf("Hub RelatedEntities len = %d (%+v), want 3", len(hub.RelatedEntities), hub.RelatedEntities)
	}
	seenNeighbors := map[string]bool{}
	for _, rel := range hub.RelatedEntities {
		if rel.Name == "PeerPrimary" || rel.Name == "CP" {
			t.Errorf("unexpected neighbor %q in RelatedEntities", rel.Name)
		}
		if seenNeighbors[rel.Name] {
			t.Errorf("duplicate neighbor %q in RelatedEntities", rel.Name)
		}
		seenNeighbors[rel.Name] = true
		if len(rel.Observations) > 3 {
			t.Errorf("neighbor %s returned %d obs, want <= 3", rel.Name, len(rel.Observations))
		}
	}

	// IncludeCheckpoints surfaces CP.
	cpHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:            "hopproj",
		Query:              "hubneedle",
		IncludeCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("checkpoint search: %v", err)
	}
	if len(cpHits) != 3 {
		t.Errorf("IncludeCheckpoints hits = %+v, want 3", cpHits)
	}

	// Explicit EntityTypes=["checkpoint"] also surfaces CP.
	cpTypeHits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project:     "hopproj",
		Query:       "hubneedle",
		EntityTypes: []string{"checkpoint"},
	})
	if err != nil {
		t.Fatalf("checkpoint type search: %v", err)
	}
	if len(cpTypeHits) != 1 || cpTypeHits[0].Name != "CP" {
		t.Errorf("EntityTypes=[checkpoint] hits = %+v, want [CP]", cpTypeHits)
	}
}

// TestSearchWithOptionsObsOrderAndMinSim verifies per-observation ordering
// (lexical match, then cosine similarity DESC NULLS LAST) and rejection of
// weak semantic noise below MinSimilarity without bumping last_accessed_at.
func TestSearchWithOptionsObsOrderAndMinSim(t *testing.T) {
	emb := controlledVecEmbedder{vecs: map[string][]float32{
		"targetquery":                    unitVec(1, 0),
		"[concept] Target: lex match":    unitVec(0, 1),     // sim 0.0, lexical match
		"[concept] Target: sem strong":   unitVec(0.8, 0.6), // sim 0.8
		"[concept] Target: sem weak":     unitVec(0.5, 0.866),
		"[concept] Noise: unrelated vec": unitVec(0.32, 0.9474), // sim 0.32 < 0.42
	}}
	h := newTestHarnessWithEmbedder(t, emb)
	defer h.close()
	ctx := context.Background()

	if _, err := h.mem.CreateEntities(ctx, "ordproj", []entity.EntityInput{
		{Name: "Target", Type: "concept", Observations: []string{"sem weak", "sem strong", "targetquery lex match"}},
		{Name: "Noise", Type: "concept", Observations: []string{"unrelated vec"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	hits, err := h.mem.SearchWithOptions(ctx, entity.SearchOptions{
		Project: "ordproj",
		Query:   "targetquery",
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0].Name != "Target" {
		t.Fatalf("hits = %+v, want only Target (Noise below 0.42 rejected)", hits)
	}
	wantObs := []string{"targetquery lex match", "sem strong", "sem weak"}
	for i, w := range wantObs {
		if i >= len(hits[0].Observations) || hits[0].Observations[i] != w {
			t.Errorf("Observations = %#v, want %#v", hits[0].Observations, wantObs)
			break
		}
	}

	var noiseLA *string
	if err := h.pool.QueryRow(ctx, `SELECT to_char(last_accessed_at, 'YYYY-MM-DD') FROM memory_entities WHERE project_id='ordproj' AND name='Noise'`).Scan(&noiseLA); err != nil {
		t.Fatalf("check noise last_accessed_at: %v", err)
	}
	if noiseLA != nil {
		t.Errorf("Noise last_accessed_at = %q, want NULL", *noiseLA)
	}
}
