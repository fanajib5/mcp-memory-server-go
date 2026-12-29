package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSchemaMigration(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping schema migration test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	if err := EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("EnsureSchema failed: %v", err)
	}

	// 1. Verify new entity types exist in memory_entity_types
	expectedTypes := []string{"task", "checkpoint", "checkpoint_trail"}
	for _, typ := range expectedTypes {
		var exists bool
		err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM memory_entity_types WHERE name = $1)", typ).Scan(&exists)
		if err != nil {
			t.Fatalf("query entity type %s: %v", typ, err)
		}
		if !exists {
			t.Errorf("entity type %q was not seeded in memory_entity_types", typ)
		}
	}

	// 2. Verify columns in memory_observations: source, session_id, agent_label, deleted_at
	obsColumns := []string{"source", "session_id", "agent_label", "deleted_at"}
	for _, col := range obsColumns {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM information_schema.columns 
				WHERE table_name = 'memory_observations' AND column_name = $1
			)`, col).Scan(&exists)
		if err != nil {
			t.Fatalf("query observation column %s: %v", col, err)
		}
		if !exists {
			t.Errorf("column %q does not exist in memory_observations", col)
		}
	}

	// 3. Verify columns in memory_history: project_id, source, session_id, agent_label
	histColumns := []string{"project_id", "source", "session_id", "agent_label"}
	for _, col := range histColumns {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM information_schema.columns 
				WHERE table_name = 'memory_history' AND column_name = $1
			)`, col).Scan(&exists)
		if err != nil {
			t.Fatalf("query history column %s: %v", col, err)
		}
		if !exists {
			t.Errorf("column %q does not exist in memory_history", col)
		}
	}

	// 4. Verify column in memory_entities: tags
	var tagsExists bool
	err = pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM information_schema.columns 
			WHERE table_name = 'memory_entities' AND column_name = 'tags'
		)`).Scan(&tagsExists)
	if err != nil {
		t.Fatalf("query entities tags column: %v", err)
	}
	if !tagsExists {
		t.Errorf("column 'tags' does not exist in memory_entities")
	}

	// 5. Verify index idx_entities_tags exists
	var idxTagsExists bool
	err = pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM pg_indexes 
			WHERE tablename = 'memory_entities' AND indexname = 'idx_entities_tags'
		)`).Scan(&idxTagsExists)
	if err != nil {
		t.Fatalf("query idx_entities_tags: %v", err)
	}
	if !idxTagsExists {
		t.Errorf("index 'idx_entities_tags' does not exist")
	}

	// 6. Verify index idx_history_project_happened exists
	var idxHistExists bool
	err = pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM pg_indexes 
			WHERE tablename = 'memory_history' AND indexname = 'idx_history_project_happened'
		)`).Scan(&idxHistExists)
	if err != nil {
		t.Fatalf("query idx_history_project_happened: %v", err)
	}
	if !idxHistExists {
		t.Errorf("index 'idx_history_project_happened' does not exist")
	}

	// 7. Verify pg_trgm extension exists
	var trgmExists bool
	err = pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')").Scan(&trgmExists)
	if err != nil {
		t.Fatalf("query pg_trgm extension: %v", err)
	}
	if !trgmExists {
		t.Errorf("extension 'pg_trgm' does not exist in pg_extension")
	}

	// 8. Verify temporal/FTS columns on memory_observations and search_tsv on memory_entities
	newObsColumns := []string{"valid_from", "valid_until", "superseded_by", "embedding_version", "content_tsv"}
	for _, col := range newObsColumns {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'memory_observations' AND column_name = $1
			)`, col).Scan(&exists)
		if err != nil {
			t.Fatalf("query observation column %s: %v", col, err)
		}
		if !exists {
			t.Errorf("column %q does not exist in memory_observations", col)
		}
	}

	var searchTsvExists bool
	err = pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'memory_entities' AND column_name = 'search_tsv'
		)`).Scan(&searchTsvExists)
	if err != nil {
		t.Fatalf("query memory_entities.search_tsv column: %v", err)
	}
	if !searchTsvExists {
		t.Errorf("column 'search_tsv' does not exist in memory_entities")
	}

	// 9. Verify new indexes exist and legacy indexes are removed
	expectedIndexes := []struct {
		table string
		name  string
	}{
		{"memory_observations", "idx_observations_embedding_hnsw"},
		{"memory_observations", "idx_observations_entity_id"},
		{"memory_observations", "idx_observations_entity_active"},
		{"memory_entities", "idx_entities_project_type_updated"},
		{"memory_entities", "idx_entities_search_tsv"},
		{"memory_observations", "idx_observations_content_tsv"},
		{"memory_entities", "idx_entities_name_trgm_ops"},
		{"memory_observations", "idx_observations_content_trgm_ops"},
	}
	for _, idx := range expectedIndexes {
		var indexDef string
		err := pool.QueryRow(ctx, `
			SELECT COALESCE((
				SELECT indexdef FROM pg_indexes
				WHERE tablename = $1 AND indexname = $2
			), '')`, idx.table, idx.name).Scan(&indexDef)
		if err != nil {
			t.Fatalf("query index %s.%s: %v", idx.table, idx.name, err)
		}
		if indexDef == "" {
			t.Errorf("index %q on %q does not exist", idx.name, idx.table)
		} else if idx.name == "idx_observations_embedding_hnsw" {
			lower := strings.ToLower(indexDef)
			for _, want := range []string{"using hnsw", "vector_cosine_ops", "m='16'", "ef_construction='64'"} {
				if !strings.Contains(lower, want) {
					t.Errorf("idx_observations_embedding_hnsw indexdef %q missing %q", indexDef, want)
				}
			}
		}
	}

	legacyIndexes := []struct {
		table string
		name  string
	}{
		{"memory_observations", "idx_observations_embedding"},
		{"memory_entities", "idx_entities_name_trgm"},
		{"memory_observations", "idx_observations_content_fts"},
	}
	for _, idx := range legacyIndexes {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM pg_indexes
				WHERE tablename = $1 AND indexname = $2
			)`, idx.table, idx.name).Scan(&exists)
		if err != nil {
			t.Fatalf("query legacy index %s.%s: %v", idx.table, idx.name, err)
		}
		if exists {
			t.Errorf("legacy index %q on %q should have been dropped", idx.name, idx.table)
		}
	}

	// 10. Review Focus #5: double EnsureSchema backfills search_tsv without bumping updated_at or NULLing v1 embeddings
	t.Run("backfill preserves updated_at and embeddings", func(t *testing.T) {
		var entityID int
		err := pool.QueryRow(ctx, `
			INSERT INTO memory_entities (project_id, name, entity_type, tags)
			VALUES ('__schema_test__', 'backdated-entity', 'concept', ARRAY['alpha', 'beta'])
			RETURNING id
		`).Scan(&entityID)
		if err != nil {
			t.Fatalf("insert test entity: %v", err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, "DELETE FROM memory_entities WHERE id = $1", entityID)
		})

		vec := make([]float32, 1024)
		vec[0] = 0.5
		vec[1] = 0.5
		var obsID int
		err = pool.QueryRow(ctx, `
			INSERT INTO memory_observations (entity_id, content, embedding, embedding_version)
			VALUES ($1, 'persisted v1 vector observation', $2::vector, 1)
			RETURNING id
		`, entityID, vecLiteral(vec)).Scan(&obsID)
		if err != nil {
			t.Fatalf("insert test observation: %v", err)
		}

		// Backdate updated_at 20 days ago and NULL out search_tsv inside a tx
		// so trg_touch_entities is always re-enabled cleanly.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin setup tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		if _, err := tx.Exec(ctx, "ALTER TABLE memory_entities DISABLE TRIGGER trg_touch_entities"); err != nil {
			t.Fatalf("disable trg_touch_entities: %v", err)
		}
		var beforeUpdatedAt time.Time
		err = tx.QueryRow(ctx, `
			UPDATE memory_entities
			SET updated_at = now() - interval '20 days', search_tsv = NULL
			WHERE id = $1
			RETURNING updated_at
		`, entityID).Scan(&beforeUpdatedAt)
		if err != nil {
			t.Fatalf("backdate entity: %v", err)
		}
		if _, err := tx.Exec(ctx, "ALTER TABLE memory_entities ENABLE TRIGGER trg_touch_entities"); err != nil {
			t.Fatalf("enable trg_touch_entities: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit setup tx: %v", err)
		}

		var tsvIsNullBefore bool
		if err := pool.QueryRow(ctx, "SELECT search_tsv IS NULL FROM memory_entities WHERE id = $1", entityID).Scan(&tsvIsNullBefore); err != nil {
			t.Fatalf("check search_tsv before EnsureSchema: %v", err)
		}
		if !tsvIsNullBefore {
			t.Fatalf("expected search_tsv to be NULL before EnsureSchema")
		}

		for i := 1; i <= 2; i++ {
			if err := EnsureSchema(ctx, pool); err != nil {
				t.Fatalf("EnsureSchema pass %d failed: %v", i, err)
			}
		}

		var searchTsvNotNull bool
		var afterUpdatedAt time.Time
		err = pool.QueryRow(ctx, `
			SELECT search_tsv IS NOT NULL, updated_at
			FROM memory_entities
			WHERE id = $1
		`, entityID).Scan(&searchTsvNotNull, &afterUpdatedAt)
		if err != nil {
			t.Fatalf("query entity after EnsureSchema: %v", err)
		}
		if !searchTsvNotNull {
			t.Errorf("expected search_tsv IS NOT NULL after EnsureSchema")
		}
		if !afterUpdatedAt.Equal(beforeUpdatedAt) {
			t.Errorf("updated_at changed after EnsureSchema: before=%s after=%s", beforeUpdatedAt, afterUpdatedAt)
		}

		var embeddingNotNull bool
		var embeddingVersion int16
		err = pool.QueryRow(ctx, `
			SELECT embedding IS NOT NULL, embedding_version
			FROM memory_observations
			WHERE id = $1
		`, obsID).Scan(&embeddingNotNull, &embeddingVersion)
		if err != nil {
			t.Fatalf("query observation after EnsureSchema: %v", err)
		}
		if !embeddingNotNull {
			t.Errorf("expected embedding IS NOT NULL after double EnsureSchema")
		}
		if embeddingVersion != 1 {
			t.Errorf("expected embedding_version = 1 after double EnsureSchema, got %d", embeddingVersion)
		}
	})
}
