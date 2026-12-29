// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package usecase

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"mcp-memory-server/internal/entity"
	"mcp-memory-server/internal/gateway"
	"mcp-memory-server/internal/repository"
)

type spyEmbedder struct {
	mu    sync.Mutex
	calls [][]string
}

func (s *spyEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	s.mu.Lock()
	cp := make([]string, len(texts))
	copy(cp, texts)
	s.calls = append(s.calls, cp)
	s.mu.Unlock()

	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, gateway.EmbeddingDim)
		v[0] = 1.0
		v[i%gateway.EmbeddingDim] = 0.5 + float32(i)*0.01
		out[i] = v
	}
	return out, nil
}

func (s *spyEmbedder) reset() {
	s.mu.Lock()
	s.calls = nil
	s.mu.Unlock()
}

func (s *spyEmbedder) snapshot() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.calls))
	for i, c := range s.calls {
		cp := make([]string, len(c))
		copy(cp, c)
		out[i] = cp
	}
	return out
}

func TestTemporalSoftDeleteHidesFromReads(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()
	const project = "softdelproj"

	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Svc", Type: "project", Observations: []string{"keep fact", "delete by id", "delete by content"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	detail, err := h.stats.GetEntityDetail(ctx, project, "Svc")
	if err != nil {
		t.Fatalf("detail: %v", err)
	}
	var idDeleteByID, idDeleteByContent int
	for _, o := range detail.Observations {
		switch o.Content {
		case "delete by id":
			idDeleteByID = o.ID
		case "delete by content":
			idDeleteByContent = o.ID
		}
	}
	if idDeleteByID == 0 || idDeleteByContent == 0 {
		t.Fatalf("missing observation IDs in %+v", detail.Observations)
	}

	if err := h.mem.DeleteObservation(ctx, project, idDeleteByID); err != nil {
		t.Fatalf("DeleteObservation: %v", err)
	}
	if err := h.mem.DeleteObservationByContent(ctx, project, "Svc", "delete by content"); err != nil {
		t.Fatalf("DeleteObservationByContent: %v", err)
	}

	// Deleting an already soft-deleted row must fail.
	if err := h.mem.DeleteObservation(ctx, project, idDeleteByID); err == nil {
		t.Fatal("expected error re-deleting already soft-deleted observation")
	}

	// Rows must still exist physically with deleted_at and valid_until set.
	for _, id := range []int{idDeleteByID, idDeleteByContent} {
		var deletedAt, validUntil *time.Time
		if err := h.pool.QueryRow(ctx,
			`SELECT deleted_at, valid_until FROM memory_observations WHERE id = $1`, id,
		).Scan(&deletedAt, &validUntil); err != nil {
			t.Fatalf("row %d missing from DB (hard-deleted?): %v", id, err)
		}
		if deletedAt == nil || validUntil == nil {
			t.Fatalf("row %d expected deleted_at and valid_until non-nil, got deleted_at=%v valid_until=%v", id, deletedAt, validUntil)
		}
	}

	// Hidden from ReadGraph.
	graph, err := h.mem.ReadGraph(ctx, project)
	if err != nil {
		t.Fatalf("ReadGraph: %v", err)
	}
	if len(graph.Entities) != 1 || !slices.Equal(graph.Entities[0].Observations, []string{"keep fact"}) {
		t.Fatalf("ReadGraph observations = %+v, want [keep fact]", graph.Entities)
	}

	// Hidden from Export.
	exp, err := h.mem.Export(ctx, project)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(exp.Entities) != 1 || !slices.Equal(exp.Entities[0].Observations, []string{"keep fact"}) {
		t.Fatalf("Export observations = %+v, want [keep fact]", exp.Entities)
	}

	// Hidden from GetEntityDetail.
	afterDetail, err := h.stats.GetEntityDetail(ctx, project, "Svc")
	if err != nil {
		t.Fatalf("GetEntityDetail after delete: %v", err)
	}
	if len(afterDetail.Observations) != 1 || afterDetail.Observations[0].Content != "keep fact" {
		t.Fatalf("GetEntityDetail observations = %+v, want [keep fact]", afterDetail.Observations)
	}

	// Hidden from ListEntities count.
	list, err := h.stats.ListEntities(ctx, project, "", "", 10)
	if err != nil {
		t.Fatalf("ListEntities: %v", err)
	}
	if len(list) != 1 || list[0].ObsCount != 1 {
		t.Fatalf("ListEntities = %+v, want ObsCount=1", list)
	}

	// Hidden from DashboardMetrics counts.
	metrics, err := h.stats.DashboardMetrics(ctx, project)
	if err != nil {
		t.Fatalf("DashboardMetrics: %v", err)
	}
	if metrics.Observations != 1 || metrics.AllObservations != 1 {
		t.Fatalf("DashboardMetrics obs=%d allObs=%d, want 1/1", metrics.Observations, metrics.AllObservations)
	}
	if len(metrics.TopByObs) != 1 || metrics.TopByObs[0].ObsCount != 1 {
		t.Fatalf("DashboardMetrics TopByObs = %+v, want ObsCount=1", metrics.TopByObs)
	}
	growthObs := 0
	for _, g := range metrics.Growth {
		growthObs += g.Observations
	}
	if growthObs != 1 {
		t.Fatalf("DashboardMetrics growth obs total = %d, want 1", growthObs)
	}

	// Hidden from ObservationByID.
	if _, _, err := h.stats.ObservationByID(ctx, project, idDeleteByID); err == nil {
		t.Fatal("ObservationByID should fail for soft-deleted row")
	}

	// History logs observation_deleted for both deletions (no extra entry for failed re-delete).
	hist, err := h.mem.GetHistory(ctx, project, "Svc", 20)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	delCount := 0
	for _, e := range hist {
		if e.Action == "observation_deleted" {
			delCount++
		}
	}
	if delCount != 2 {
		t.Fatalf("observation_deleted history count = %d, want 2; hist=%+v", delCount, hist)
	}
}

func TestTemporalSupersedeObservation(t *testing.T) {
	spy := &spyEmbedder{}
	h := newTestHarnessWithEmbedder(t, spy)
	defer h.close()
	ctx := context.Background()
	const project = "superproj"

	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{
			Name:         "DB",
			Type:         "tool",
			Observations: []string{"port is 5432", "engine is mysql"},
			Confidences:  []float64{0.85, 0.4},
		},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Supersede with nil confidence -> copies 0.85.
	src := "antigravity"
	sess := "sess-sup-1"
	agent := "Antigravity @ test"
	oldID1, newID1, err := h.mem.SupersedeObservation(ctx, project, "DB", "port is 5432", "port is 5433", nil, entity.Attribution{
		Source:     &src,
		SessionID:  &sess,
		AgentLabel: &agent,
	})
	if err != nil {
		t.Fatalf("SupersedeObservation #1: %v", err)
	}
	if oldID1 == 0 || newID1 == 0 || oldID1 == newID1 {
		t.Fatalf("unexpected IDs old=%d new=%d", oldID1, newID1)
	}

	var oldValidUntil, oldDeletedAt *time.Time
	var oldSupersededBy *int
	if err := h.pool.QueryRow(ctx,
		`SELECT valid_until, deleted_at, superseded_by FROM memory_observations WHERE id = $1`, oldID1,
	).Scan(&oldValidUntil, &oldDeletedAt, &oldSupersededBy); err != nil {
		t.Fatalf("query old row: %v", err)
	}
	if oldValidUntil == nil || oldDeletedAt != nil || oldSupersededBy == nil || *oldSupersededBy != newID1 {
		t.Fatalf("old row state invalid: valid_until=%v deleted_at=%v superseded_by=%v (want %d)",
			oldValidUntil, oldDeletedAt, oldSupersededBy, newID1)
	}

	var newContent string
	var newConf *float64
	var newValidFrom *time.Time
	var newValidUntil, newDeletedAt *time.Time
	var newEmbVer int16
	var hasEmb bool
	var newSrc, newSess, newAgent *string
	if err := h.pool.QueryRow(ctx,
		`SELECT content, confidence, valid_from, valid_until, deleted_at, embedding IS NOT NULL, embedding_version, source, session_id, agent_label
		 FROM memory_observations WHERE id = $1`, newID1,
	).Scan(&newContent, &newConf, &newValidFrom, &newValidUntil, &newDeletedAt, &hasEmb, &newEmbVer, &newSrc, &newSess, &newAgent); err != nil {
		t.Fatalf("query new row: %v", err)
	}
	if newContent != "port is 5433" || newValidFrom == nil || newValidUntil != nil || newDeletedAt != nil {
		t.Fatalf("new row state invalid: content=%q valid_from=%v valid_until=%v deleted_at=%v",
			newContent, newValidFrom, newValidUntil, newDeletedAt)
	}
	if newConf == nil || math.Abs(*newConf-0.85) > 0.01 {
		t.Fatalf("copied confidence = %v, want ~0.85", newConf)
	}
	if !hasEmb || newEmbVer != gateway.CurrentEmbeddingVersion {
		t.Fatalf("new row embedding state: hasEmb=%v version=%d, want true/%d", hasEmb, newEmbVer, gateway.CurrentEmbeddingVersion)
	}
	if newSrc == nil || *newSrc != src || newSess == nil || *newSess != sess || newAgent == nil || *newAgent != agent {
		t.Fatalf("attribution not persisted: src=%v sess=%v agent=%v", newSrc, newSess, newAgent)
	}

	// Supersede with explicit confidence (clamped from 1.5 -> 1.0).
	override := 1.5
	_, newID2, err := h.mem.SupersedeObservation(ctx, project, "DB", "engine is mysql", "engine is postgres", &override)
	if err != nil {
		t.Fatalf("SupersedeObservation #2: %v", err)
	}
	var conf2 *float64
	if err := h.pool.QueryRow(ctx, `SELECT confidence FROM memory_observations WHERE id = $1`, newID2).Scan(&conf2); err != nil {
		t.Fatalf("query conf2: %v", err)
	}
	if conf2 == nil || *conf2 != 1.0 {
		t.Fatalf("overridden confidence = %v, want 1.0", conf2)
	}

	// History logs observation_superseded with old/new values and attribution.
	hist, err := h.mem.GetHistory(ctx, project, "DB", 10)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	foundSup := false
	for _, e := range hist {
		if e.Action == "observation_superseded" && e.OldValue != nil && *e.OldValue == "port is 5432" {
			foundSup = true
			if e.NewValue == nil || *e.NewValue != "port is 5433" {
				t.Fatalf("history new_value = %v, want 'port is 5433'", e.NewValue)
			}
			if e.Source == nil || *e.Source != src {
				t.Fatalf("history source = %v, want %q", e.Source, src)
			}
		}
	}
	if !foundSup {
		t.Fatalf("observation_superseded history entry not found in %+v", hist)
	}

	// Active reads hide superseded observations.
	detail, err := h.stats.GetEntityDetail(ctx, project, "DB")
	if err != nil {
		t.Fatalf("GetEntityDetail: %v", err)
	}
	gotContents := make([]string, 0, len(detail.Observations))
	for _, o := range detail.Observations {
		gotContents = append(gotContents, o.Content)
	}
	if !slices.Equal(gotContents, []string{"port is 5433", "engine is postgres"}) {
		t.Fatalf("active detail observations = %v, want [port is 5433 engine is postgres]", gotContents)
	}
}

func TestTemporalSupersedeRejectsInactive(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()
	const project = "rejectproj"

	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Cfg", Type: "concept", Observations: []string{"v1", "to delete"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, _, err := h.mem.SupersedeObservation(ctx, project, "Cfg", "v1", "v2", nil); err != nil {
		t.Fatalf("initial supersede: %v", err)
	}
	if err := h.mem.DeleteObservationByContent(ctx, project, "Cfg", "to delete"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	var countBefore int
	if err := h.pool.QueryRow(ctx, `SELECT COUNT(*) FROM memory_observations`).Scan(&countBefore); err != nil {
		t.Fatalf("count before: %v", err)
	}

	if _, _, err := h.mem.SupersedeObservation(ctx, project, "Cfg", "v1", "v3", nil); err == nil {
		t.Fatal("expected error superseding already-superseded observation")
	}
	if _, _, err := h.mem.SupersedeObservation(ctx, project, "Cfg", "to delete", "resurrected", nil); err == nil {
		t.Fatal("expected error superseding soft-deleted observation")
	}
	if _, _, err := h.mem.SupersedeObservation(ctx, project, "Cfg", "missing", "new", nil); err == nil {
		t.Fatal("expected error superseding nonexistent observation")
	}
	if _, _, err := h.mem.SupersedeObservation(ctx, project, "Cfg", "v2", "   ", nil); err == nil {
		t.Fatal("expected error superseding with blank content")
	}

	var countAfter int
	if err := h.pool.QueryRow(ctx, `SELECT COUNT(*) FROM memory_observations`).Scan(&countAfter); err != nil {
		t.Fatalf("count after: %v", err)
	}
	if countAfter != countBefore {
		t.Fatalf("observation row count changed on rejected supersedes: before=%d after=%d", countBefore, countAfter)
	}
}

func TestTemporalAllObsRemovedEntityStillValid(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()
	const project = "emptyobsproj"

	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Ghost", Type: "concept", Observations: []string{"first", "second"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := h.mem.DeleteObservationByContent(ctx, project, "Ghost", "first"); err != nil {
		t.Fatalf("delete first: %v", err)
	}
	if _, _, err := h.mem.SupersedeObservation(ctx, project, "Ghost", "second", "second-v2", nil); err != nil {
		t.Fatalf("supersede second: %v", err)
	}
	if err := h.mem.DeleteObservationByContent(ctx, project, "Ghost", "second-v2"); err != nil {
		t.Fatalf("delete second-v2: %v", err)
	}

	graph, err := h.mem.ReadGraph(ctx, project)
	if err != nil {
		t.Fatalf("ReadGraph: %v", err)
	}
	if len(graph.Entities) != 1 || graph.Entities[0].Name != "Ghost" || len(graph.Entities[0].Observations) != 0 {
		t.Fatalf("ReadGraph = %+v, want Ghost with 0 observations", graph.Entities)
	}

	detail, err := h.stats.GetEntityDetail(ctx, project, "Ghost")
	if err != nil {
		t.Fatalf("GetEntityDetail: %v", err)
	}
	if detail.Name != "Ghost" || len(detail.Observations) != 0 {
		t.Fatalf("GetEntityDetail = %+v, want Ghost with 0 observations", detail)
	}

	list, err := h.stats.ListEntities(ctx, project, "", "", 10)
	if err != nil {
		t.Fatalf("ListEntities: %v", err)
	}
	if len(list) != 1 || list[0].ObsCount != 0 {
		t.Fatalf("ListEntities = %+v, want Ghost with ObsCount=0", list)
	}

	metrics, err := h.stats.DashboardMetrics(ctx, project)
	if err != nil {
		t.Fatalf("DashboardMetrics: %v", err)
	}
	if metrics.Sparse != 1 || metrics.Observations != 0 {
		t.Fatalf("DashboardMetrics Sparse=%d Observations=%d, want 1/0", metrics.Sparse, metrics.Observations)
	}
}

func TestDedupOnCreateAddAndImport(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()
	const project = "dedupproj"

	// CreateEntities: intra-batch whitespace dupe, blank, and case-sensitive distinction.
	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{
			Name: "App",
			Type: "project",
			Observations: []string{
				"uses PostgreSQL 17",
				"  uses   PostgreSQL\t17  ",
				"   \t\n  ",
				"API enabled",
				"api enabled",
			},
		},
	}); err != nil {
		t.Fatalf("CreateEntities: %v", err)
	}

	// Re-calling CreateEntities skips already-active whitespace variant.
	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{
			Name:         "App",
			Type:         "project",
			Observations: []string{"uses\nPostgreSQL   17", "new fact"},
		},
	}); err != nil {
		t.Fatalf("CreateEntities repeat: %v", err)
	}

	// AddObservations skips existing active dupe, intra-batch dupe, and blank.
	if err := h.mem.AddObservations(ctx, project, "App", []string{
		"  new   fact ",
		"added once",
		"added\tonce",
		"",
	}, nil); err != nil {
		t.Fatalf("AddObservations: %v", err)
	}

	// Import skips existing active dupe, intra-batch dupe, and blank.
	impRes, err := h.mem.Import(ctx, project, &entity.ExportPayload{
		Entities: []entity.ExportEntity{
			{
				Name: "App",
				Type: "project",
				Observations: []string{
					"  API   enabled ",
					"imported fact",
					" imported  fact ",
					"   ",
				},
			},
			{
				Name:         "Other",
				Type:         "concept",
				Observations: []string{"alpha", "  alpha  ", "Alpha"},
			},
		},
		Relations: []entity.ExportRelation{
			{From: "App", RelationType: "USES", To: "Other"},
		},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if impRes.EntitiesCreated != 1 || impRes.RelationsCreated != 1 {
		t.Fatalf("ImportResult = %+v, want EntitiesCreated=1 RelationsCreated=1", impRes)
	}

	detail, err := h.stats.GetEntityDetail(ctx, project, "App")
	if err != nil {
		t.Fatalf("GetEntityDetail App: %v", err)
	}
	wantApp := []string{"uses PostgreSQL 17", "API enabled", "api enabled", "new fact", "added once", "imported fact"}
	gotApp := make([]string, 0, len(detail.Observations))
	for _, o := range detail.Observations {
		gotApp = append(gotApp, o.Content)
	}
	if !slices.Equal(gotApp, wantApp) {
		t.Fatalf("App observations = %q, want %q", gotApp, wantApp)
	}

	otherDetail, err := h.stats.GetEntityDetail(ctx, project, "Other")
	if err != nil {
		t.Fatalf("GetEntityDetail Other: %v", err)
	}
	wantOther := []string{"alpha", "Alpha"}
	gotOther := make([]string, 0, len(otherDetail.Observations))
	for _, o := range otherDetail.Observations {
		gotOther = append(gotOther, o.Content)
	}
	if !slices.Equal(gotOther, wantOther) {
		t.Fatalf("Other observations = %q, want %q", gotOther, wantOther)
	}

	// Re-adding a previously soft-deleted observation should be allowed.
	if err := h.mem.DeleteObservationByContent(ctx, project, "App", "added once"); err != nil {
		t.Fatalf("delete added once: %v", err)
	}
	if err := h.mem.AddObservations(ctx, project, "App", []string{"added once"}, nil); err != nil {
		t.Fatalf("re-add deleted observation: %v", err)
	}
	detailAfter, err := h.stats.GetEntityDetail(ctx, project, "App")
	if err != nil {
		t.Fatalf("GetEntityDetail App after re-add: %v", err)
	}
	found := false
	for _, o := range detailAfter.Observations {
		if o.Content == "added once" {
			found = true
		}
	}
	if !found {
		t.Fatalf("re-added observation missing from active observations: %+v", detailAfter.Observations)
	}
}

func TestContextualEmbeddingAndCheckpointSkip(t *testing.T) {
	spy := &spyEmbedder{}
	h := newTestHarnessWithEmbedder(t, spy)
	defer h.close()
	ctx := context.Background()
	const project = "ctxembproj"

	// CreateEntities batches all non-checkpoint non-blank observations in 1 call.
	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Alpha", Type: "project", Observations: []string{"fact A1", "   ", "fact A2"}},
		{Name: "cp:active", Type: "checkpoint", Observations: []string{"focus: work"}},
		{Name: "cp:trail", Type: "checkpoint_trail", Observations: []string{"[t] breadcrumb"}},
		{Name: "Beta", Type: "tool", Observations: []string{"fact B1"}},
	}); err != nil {
		t.Fatalf("CreateEntities: %v", err)
	}

	calls := spy.snapshot()
	if len(calls) != 1 {
		t.Fatalf("CreateEntities made %d Embed calls, want 1; calls=%v", len(calls), calls)
	}
	wantBatch := []string{
		"[project] Alpha: fact A1",
		"[project] Alpha: fact A2",
		"[tool] Beta: fact B1",
	}
	if !slices.Equal(calls[0], wantBatch) {
		t.Fatalf("CreateEntities batch = %q, want %q", calls[0], wantBatch)
	}

	// Verify DB embedding_version = 2 for non-checkpoints and NULL/v1 for checkpoints.
	var v2Count, cpEmbCount int
	if err := h.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.entity_type NOT IN ('checkpoint', 'checkpoint_trail')
		  AND o.embedding IS NOT NULL AND o.embedding_version = 2`).Scan(&v2Count); err != nil {
		t.Fatalf("count v2: %v", err)
	}
	if v2Count != 3 {
		t.Fatalf("v2 non-checkpoint obs count = %d, want 3", v2Count)
	}
	if err := h.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.entity_type IN ('checkpoint', 'checkpoint_trail')
		  AND o.embedding IS NOT NULL`).Scan(&cpEmbCount); err != nil {
		t.Fatalf("count checkpoint emb: %v", err)
	}
	if cpEmbCount != 0 {
		t.Fatalf("checkpoint obs unexpectedly embedded: %d", cpEmbCount)
	}

	// AddObservations contextualizes using existing entity type and skips checkpoints.
	spy.reset()
	if err := h.mem.AddObservations(ctx, project, "Beta", []string{"fact B2"}, nil); err != nil {
		t.Fatalf("AddObservations Beta: %v", err)
	}
	if err := h.mem.AddObservations(ctx, project, "cp:active", []string{"focus: next"}, nil); err != nil {
		t.Fatalf("AddObservations checkpoint: %v", err)
	}
	calls = spy.snapshot()
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"[tool] Beta: fact B2"}) {
		t.Fatalf("AddObservations embed calls = %q, want [[tool] Beta: fact B2]", calls)
	}

	// UpdateObservation and UpdateObservationByContent contextualize with entity metadata.
	spy.reset()
	betaDetail, err := h.stats.GetEntityDetail(ctx, project, "Beta")
	if err != nil {
		t.Fatalf("detail Beta: %v", err)
	}
	if err := h.mem.UpdateObservation(ctx, project, betaDetail.Observations[0].ID, "fact B1 edited", nil); err != nil {
		t.Fatalf("UpdateObservation: %v", err)
	}
	if err := h.mem.UpdateObservationByContent(ctx, project, "Beta", "fact B2", "fact B2 edited", nil); err != nil {
		t.Fatalf("UpdateObservationByContent: %v", err)
	}
	calls = spy.snapshot()
	if len(calls) != 2 ||
		!slices.Equal(calls[0], []string{"[tool] Beta: fact B1 edited"}) ||
		!slices.Equal(calls[1], []string{"[tool] Beta: fact B2 edited"}) {
		t.Fatalf("update embed calls = %q", calls)
	}

	// UpdateEntity on <= 50 active observations re-embeds to v2 with new prefix.
	spy.reset()
	if err := h.mem.UpdateEntity(ctx, project, "Beta", "BetaRenamed", "decision"); err != nil {
		t.Fatalf("UpdateEntity <=50: %v", err)
	}
	calls = spy.snapshot()
	if len(calls) != 1 || !slices.Equal(calls[0], []string{
		"[decision] BetaRenamed: fact B1 edited",
		"[decision] BetaRenamed: fact B2 edited",
	}) {
		t.Fatalf("UpdateEntity <=50 embed calls = %q", calls)
	}
	var betaV2 int
	if err := h.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND e.name = 'BetaRenamed' AND o.embedding_version = 2`, project).Scan(&betaV2); err != nil {
		t.Fatalf("count beta v2: %v", err)
	}
	if betaV2 != 2 {
		t.Fatalf("BetaRenamed v2 count = %d, want 2", betaV2)
	}

	// UpdateEntity on > 50 active observations marks all v1 and does not re-embed.
	bigObs := make([]string, 51)
	for i := range bigObs {
		bigObs[i] = fmt.Sprintf("bulk fact %02d", i)
	}
	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Big", Type: "concept", Observations: bigObs},
	}); err != nil {
		t.Fatalf("CreateEntities Big: %v", err)
	}
	spy.reset()
	if err := h.mem.UpdateEntity(ctx, project, "Big", "BigRenamed", "project"); err != nil {
		t.Fatalf("UpdateEntity >50: %v", err)
	}
	if calls := spy.snapshot(); len(calls) != 0 {
		t.Fatalf("UpdateEntity >50 should not re-embed synchronously, got calls=%q", calls)
	}
	var bigV1 int
	if err := h.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND e.name = 'BigRenamed' AND o.embedding_version = 1`, project).Scan(&bigV1); err != nil {
		t.Fatalf("count big v1: %v", err)
	}
	if bigV1 != 51 {
		t.Fatalf("BigRenamed v1 count = %d, want 51", bigV1)
	}
}

func TestUpdateObservationEmbeddingNoHistory(t *testing.T) {
	h := newTestHarness(t)
	defer h.close()
	ctx := context.Background()
	const project = "embnohist"

	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Node", Type: "concept", Observations: []string{"stable fact"}},
	}); err != nil {
		t.Fatalf("CreateEntities: %v", err)
	}

	var obsID int
	var validFromBefore time.Time
	if err := h.pool.QueryRow(ctx, `
		SELECT o.id, o.valid_from FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND e.name = 'Node'`, project).Scan(&obsID, &validFromBefore); err != nil {
		t.Fatalf("query obs: %v", err)
	}

	vec := make([]float32, gateway.EmbeddingDim)
	vec[0] = 0.75
	repo := repository.NewMemoryRepository(h.pool)
	if err := repo.UpdateObservationEmbedding(ctx, obsID, vec, gateway.CurrentEmbeddingVersion); err != nil {
		t.Fatalf("UpdateObservationEmbedding: %v", err)
	}

	var hasEmb bool
	var embVer int16
	var validFromAfter time.Time
	if err := h.pool.QueryRow(ctx,
		`SELECT embedding IS NOT NULL, embedding_version, valid_from FROM memory_observations WHERE id = $1`, obsID,
	).Scan(&hasEmb, &embVer, &validFromAfter); err != nil {
		t.Fatalf("query updated obs: %v", err)
	}
	if !hasEmb || embVer != gateway.CurrentEmbeddingVersion {
		t.Fatalf("got hasEmb=%v version=%d, want true/%d", hasEmb, embVer, gateway.CurrentEmbeddingVersion)
	}
	if !validFromAfter.Equal(validFromBefore) {
		t.Fatalf("valid_from changed: before=%v after=%v", validFromBefore, validFromAfter)
	}

	hist, err := h.mem.GetHistory(ctx, project, "Node", 10)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(hist) != 1 || hist[0].Action != "observation_created" {
		t.Fatalf("expected only observation_created history entry, got %+v", hist)
	}
}

func TestTemporalEditWithoutEmbeddingMarksStale(t *testing.T) {
	spy := &spyEmbedder{}
	h := newTestHarnessWithEmbedder(t, spy)
	defer h.close()
	ctx := context.Background()
	const project = "staleeditproj"

	if _, err := h.mem.CreateEntities(ctx, project, []entity.EntityInput{
		{Name: "Item", Type: "concept", Observations: []string{"by id v1", "by content v1", "unchanged v1"}},
	}); err != nil {
		t.Fatalf("CreateEntities: %v", err)
	}

	detail, err := h.stats.GetEntityDetail(ctx, project, "Item")
	if err != nil {
		t.Fatalf("GetEntityDetail: %v", err)
	}
	idByID := detail.Observations[0].ID
	idByContent := detail.Observations[1].ID
	idUnchanged := detail.Observations[2].ID

	// Disable embedder to simulate OLLAMA_URL unset or embed failure/timeout.
	h.mem.embedder = nil

	if err := h.mem.UpdateObservation(ctx, project, idByID, "by id v2", nil); err != nil {
		t.Fatalf("UpdateObservation: %v", err)
	}
	if err := h.mem.UpdateObservationByContent(ctx, project, "Item", "by content v1", "by content v2", nil); err != nil {
		t.Fatalf("UpdateObservationByContent: %v", err)
	}
	if err := h.mem.UpdateObservation(ctx, project, idUnchanged, "unchanged v1", nil); err != nil {
		t.Fatalf("UpdateObservation unchanged: %v", err)
	}

	for _, tc := range []struct {
		name    string
		id      int
		wantVer int16
	}{
		{"UpdateObservation changed", idByID, 1},
		{"UpdateObservationByContent changed", idByContent, 1},
		{"UpdateObservation unchanged", idUnchanged, gateway.CurrentEmbeddingVersion},
	} {
		var hasEmb bool
		var ver int16
		if err := h.pool.QueryRow(ctx,
			`SELECT embedding IS NOT NULL, embedding_version FROM memory_observations WHERE id = $1`, tc.id,
		).Scan(&hasEmb, &ver); err != nil {
			t.Fatalf("%s query: %v", tc.name, err)
		}
		if !hasEmb || ver != tc.wantVer {
			t.Fatalf("%s: got hasEmb=%v version=%d, want true/%d", tc.name, hasEmb, ver, tc.wantVer)
		}
	}
}
