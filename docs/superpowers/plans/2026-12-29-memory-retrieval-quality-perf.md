# Memory Retrieval Quality, Temporal Graph, Performance & Code Hygiene Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Upgrade `mcp-memory-server-go` retrieval accuracy, temporal knowledge lifecycle, PostgreSQL/pgvector indexing performance, and code reliability while preserving full backward compatibility with existing MCP tools and tests.

**Architecture:** Replace linear score fusion and unindexed full-scan queries with a 2-step indexed lexical channel (GIN FTS + escaped `LIKE` trigram + entity trigram) fused via Reciprocal Rank Fusion (`k=60`) with an HNSW iterative-scan semantic channel (`bge-m3`, contextual embeddings v2). Add bi-temporal observation columns (`valid_from`, `valid_until`, `superseded_by`, active `deleted_at`), write/import deduplication, opt-in 1-hop graph expansion, batched hydration (eliminating N+1), targeted `SessionBootstrap`, strict transaction/cursor error checking, graceful `ChatUseCase` shutdown, and a deterministic retrieval evaluation suite.

**Tech Stack:** Go 1.26, `pgx/v5`, PostgreSQL 17, `pgvector` 0.8+, `pg_trgm`, Ollama `bge-m3` (1024-dim), `modelcontextprotocol/go-sdk`.

**Spec:** [2026-12-29-memory-retrieval-quality-perf-design.md](file:///home/faiqn/code/personal/mcp-memory-server-go/docs/superpowers/specs/2026-12-29-memory-retrieval-quality-perf-design.md)

## Global Constraints

- Single Go 1.26 binary; zero new Go modules; zero new external services or containers beyond existing PostgreSQL (`pgvector/pgvector:pg17`) and Ollama (`bge-m3`).
- All schema migrations live in `internal/repository/schema.sql`, must be idempotent, and MUST NOT wipe/NULL existing `embedding` rows or bump existing `memory_entities.updated_at`.
- Backward compatibility: keep `MemoryUseCase.Search(ctx, project, query, limit, filterParams ...[]string)` intact; keep `memory_search` JSON shape identical when `expand_hops == 0` and `include_historical == false`; keep `memory_update_observation` / `UpdateObservation` in-place semantics; keep `go test ./...` green when `DATABASE_URL` is unset.
- Exact constants: `CurrentEmbeddingVersion = 2`, `SEMANTIC_MIN_SIMILARITY` default `0.42`, `EMBED_TIMEOUT_SECONDS` default `15`, RRF `k = 60`, exact entity-name bonus `+0.015`, bounded recency `[0.75, 1.0]` with 90-day decay constant, HNSW `m = 16`, `ef_construction = 64`, `ef_search = 100`, `hnsw.iterative_scan = 'relaxed_order'`.
- `expand_hops` defaults to `0` (clamped to `[0, 1]`), cap 3 neighbors per primary entity, cap 3 newest active observations per neighbor.
- Internal types `checkpoint` and `checkpoint_trail` are excluded by default from `Search` and `GetTopEntities`, and skipped from embedding on write and during `-backfill-embeddings`.
- Do NOT set a short `http.Server.WriteTimeout` (SSE `/events` and streamable `/mcp` are long-lived).
- All code comments and documentation must be written in English; run `go test` and `go vet` before claiming completion.

## Review Focus

1. **Empty, whitespace-only, or punctuation-only queries** (`""`, `"   "`, `"---"`) must never cause PostgreSQL `tsquery` syntax errors and must return an empty non-nil `[]entity.SearchResult{}` — pinned in Task 4 (`TestSearchHelpers`, `TestSearchEmptyAndPunctuationQueries`).
2. **SQL `LIKE` wildcard characters in identifiers** (`pg_hba`, `100%`, `a\b`) must match literally via `escapeLike` + `ESCAPE '\'` and never act as wildcards — pinned in Task 4 (`TestSearchHelpers`, `TestSearchWildcardIdentifiers`).
3. **Entities whose observations are all soft-deleted or superseded** must remain valid in `ReadGraph`, `GetEntityDetail`, and `Search` without panics or NULL-average errors — pinned in Task 3 (`TestTemporalAllObsRemovedEntityStillValid`).
4. **Superseding an already-superseded or soft-deleted observation** must return an error without creating duplicate replacement rows — pinned in Task 3 (`TestTemporalSupersedeRejectsInactive`).
5. **Re-running `EnsureSchema` on a populated DB with backdated `updated_at` and v1 embeddings** must populate `search_tsv` without bumping `updated_at` and without NULLing existing embeddings — pinned in Task 2 (`TestSchemaMigration`).

---

### Task 1: Config, Domain Types, Normalization & Contextual Embedding Helpers

**Files:**
- Modify: `internal/config/config.go`
- Create: `internal/config/config_test.go`
- Modify: `internal/entity/export.go`
- Modify: `internal/entity/memory.go`
- Modify: `internal/gateway/embedding.go`
- Modify: `internal/gateway/embedding_test.go`
- Modify: `internal/usecase/normalize.go`
- Modify: `internal/usecase/normalize_test.go`
- Modify: `internal/usecase/chat_tools.go`

**Interfaces:**
- Produces:
  - `config.Config.SemanticMinSimilarity float64` (env `SEMANTIC_MIN_SIMILARITY`, default `0.42`, valid `(0, 1]`)
  - `config.Config.EmbedTimeout time.Duration` (env `EMBED_TIMEOUT_SECONDS`, default `15`, valid `>= 1`)
  - `config.EntityTypes() []string` returning `[]string{"project", "person", "decision", "tool", "concept", "place", "task"}`
  - `entity.SearchOptions{Project, Query string; Limit int; EntityTypes, TagsAny []string; IncludeHistorical, IncludeCheckpoints bool; ExpandHops int; MinSimilarity float64}`
  - `entity.RelatedEntity{Name, Type, Relation string; Observations []string}` (JSON tags: `name`, `type`, `relation`, `observations,omitempty`)
  - `entity.HistoricalObservation{Content, ValidFrom, ValidUntil string; SupersededBy *int}` (JSON tags: `content`, `validFrom`, `validUntil`, `supersededBy,omitempty`)
  - `entity.SearchResult` adds `RelatedEntities []RelatedEntity` (`json:"relatedEntities,omitempty"`) and `HistoricalObservations []HistoricalObservation` (`json:"historicalObservations,omitempty"`)
  - `entity.Observation` adds `ValidFrom string` (`json:"validFrom,omitempty"`), `ValidUntil *string` (`json:"validUntil,omitempty"`), `SupersededBy *int` (`json:"supersededBy,omitempty"`)
  - `gateway.CurrentEmbeddingVersion int16 = 2`
  - `gateway.FormatObservationForEmbedding(entityType, entityName, content string) string`
  - `gateway.IsInternalCheckpointType(entityType string) bool`
  - `usecase.NormalizeObservationContent(s string) string`

- [ ] **Step 1: Write failing unit tests**
  - `internal/config/config_test.go`: `TestConfigRetrievalDefaultsAndBounds` (unset → `0.42` & `15s`; valid `"0.55"` / `"30"` → parsed; invalid `"0"`, `"1.5"`, `"-3"`, `"abc"` → fall back to defaults; `EntityTypes()` contains `"task"` and omits `"checkpoint"`/`"checkpoint_trail"`).
  - `internal/gateway/embedding_test.go`: `TestFormatObservationForEmbedding` (`("project", "MIS-APAR", "port 5433")` → `"[project] MIS-APAR: port 5433"`; empty type → `"concept"`; surrounding whitespace trimmed) and `TestIsInternalCheckpointType` (`"checkpoint"`, `"checkpoint_trail"`, `" CHECKPOINT "` → true; `"task"`, `"project"`, `""` → false).
  - `internal/usecase/normalize_test.go`: `TestNormalizeObservationContent` (`"  uses   pg\n\t17  "` → `"uses pg 17"`; case preserved: `"Uses PG"` ≠ `"uses pg"`; whitespace-only → `""`).

- [ ] **Step 2: Run tests to verify they fail**
  Run: `go test -v ./internal/config ./internal/gateway ./internal/usecase -run 'TestConfigRetrieval|TestFormatObservation|TestIsInternalCheckpoint|TestNormalizeObservationContent'`
  Expected: FAIL (undefined fields/functions).

- [ ] **Step 3: Implement minimal code**
  - `internal/config/config.go`: add `SemanticMinSimilarity` and `EmbedTimeout` fields to `Config`, parse `SEMANTIC_MIN_SIMILARITY` (`strconv.ParseFloat`, accept only `> 0 && <= 1`) and `EMBED_TIMEOUT_SECONDS` (`strconv.Atoi`, accept only `>= 1`) in `Load()` (extract pure helper `parseSemanticMinSimilarity(raw string) float64` and `parseEmbedTimeout(raw string) time.Duration` so tests don't need `log.Fatal`), add `"task"` to `EntityTypes()`.
  - `internal/entity/export.go` & `internal/entity/memory.go`: add structs and fields listed under Produces.
  - `internal/gateway/embedding.go`: add `CurrentEmbeddingVersion`, `FormatObservationForEmbedding`, and `IsInternalCheckpointType`.
  - `internal/usecase/normalize.go`: add `NormalizeObservationContent` using `strings.Join(strings.Fields(s), " ")`.
  - `internal/usecase/chat_tools.go`: change `entityTypeList()` to reuse `config.EntityTypes()`.

- [ ] **Step 4: Run tests to verify they pass**
  Run: `go test -v ./internal/config ./internal/gateway ./internal/usecase -run 'TestConfigRetrieval|TestFormatObservation|TestIsInternalCheckpoint|TestNormalize'`
  Expected: PASS.

- [ ] **Step 5: Commit**
  ```bash
  git add internal/config internal/entity internal/gateway internal/usecase/normalize.go internal/usecase/normalize_test.go internal/usecase/chat_tools.go
  git commit -m "feat: add retrieval config, temporal types, normalization, and contextual embed helpers"
  ```

---

### Task 2: Schema Migration & PostgreSQL/pgvector Indexing

**Files:**
- Modify: `internal/repository/schema.sql`
- Modify: `internal/repository/schema_test.go`

**Interfaces:**
- Consumes: PostgreSQL 17 with `pgvector` and `pg_trgm`.
- Produces:
  - Extension `pg_trgm`
  - `memory_observations` columns: `valid_from TIMESTAMPTZ NOT NULL DEFAULT now()`, `valid_until TIMESTAMPTZ`, `superseded_by INTEGER REFERENCES memory_observations(id) ON DELETE SET NULL`, `embedding_version SMALLINT NOT NULL DEFAULT 1`, `content_tsv tsvector GENERATED ALWAYS AS (to_tsvector('simple', coalesce(content, ''))) STORED`
  - `memory_entities` column: `search_tsv tsvector` + trigger `trg_entities_search_tsv` (`BEFORE INSERT OR UPDATE OF name, tags`) + idempotent backfill preserving `updated_at`
  - Indexes: `idx_observations_embedding_hnsw` (`hnsw`, `vector_cosine_ops`, `m = 16, ef_construction = 64`), `idx_observations_entity_id`, `idx_observations_entity_active`, `idx_entities_project_type_updated`, `idx_entities_search_tsv`, `idx_observations_content_tsv`, `idx_entities_name_trgm_ops`, `idx_observations_content_trgm_ops`; drops obsolete `idx_observations_embedding`, `idx_entities_name_trgm`, `idx_observations_content_fts`.

- [ ] **Step 1: Extend `TestSchemaMigration` in `internal/repository/schema_test.go`**
  - Verify `pg_trgm` extension exists in `pg_extension`.
  - Verify new columns on `memory_observations` (`valid_from`, `valid_until`, `superseded_by`, `embedding_version`, `content_tsv`) and `memory_entities` (`search_tsv`).
  - Verify all new indexes exist in `pg_indexes` and legacy `idx_observations_embedding`, `idx_entities_name_trgm`, `idx_observations_content_fts` do not.
  - Review Focus #5 assertion: insert a test entity with backdated `updated_at` (20 days ago) and an observation with a non-NULL 1024-dim vector and `embedding_version = 1`, NULL out `search_tsv`, re-run `EnsureSchema`, then assert: `search_tsv IS NOT NULL`, `updated_at` is unchanged, `embedding IS NOT NULL`, and `embedding_version = 1`. Clean up inserted test rows via `t.Cleanup`.

- [ ] **Step 2: Run test to verify it fails**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/repository -run TestSchemaMigration`
  Expected: FAIL (missing `pg_trgm`/columns/indexes).

- [ ] **Step 3: Update `internal/repository/schema.sql`**
  - Apply all schema changes from Spec Section 4 idempotently.
  - Guard the one-time `search_tsv` backfill inside `DO $$ ... END $$;`: only run when `EXISTS (SELECT 1 FROM memory_entities WHERE search_tsv IS NULL)`, temporarily disabling `trg_touch_entities` around the `UPDATE` and re-enabling it immediately afterward (inside the same block, so any error rolls back cleanly).
  - Keep existing `embedding` rows untouched (do NOT NULL existing `vector(1024)` values when replacing `ivfflat` with `hnsw`).

- [ ] **Step 4: Run test to verify it passes**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/repository -run TestSchemaMigration`
  Expected: PASS (idempotent on double `EnsureSchema`).

- [ ] **Step 5: Commit**
  ```bash
  git add internal/repository/schema.sql internal/repository/schema_test.go
  git commit -m "feat(schema): migrate to HNSW, indexed FTS/trgm, and bi-temporal observation columns"
  ```

---

### Task 3: Soft-Delete, Temporal Superseding, Write/Import Deduplication & Repository Hygiene

**Files:**
- Modify: `internal/repository/memory.go`
- Modify: `internal/repository/observations.go`
- Modify: `internal/repository/export.go`
- Modify: `internal/repository/graph.go`
- Modify: `internal/repository/stats.go`
- Modify: `internal/repository/dashboard.go`
- Modify: `internal/repository/history.go`
- Modify: `internal/usecase/memory.go`
- Modify: `internal/usecase/crud.go`
- Create: `internal/usecase/temporal_dedup_test.go`

**Interfaces:**
- Consumes: Task 1 helpers/types and Task 2 schema.
- Produces on `repository.MemoryRepository`:
  - `GetEntityType(ctx context.Context, project, entityName string) (string, error)` (returns `""` and `nil` if entity does not exist)
  - `GetObservationEntityMeta(ctx context.Context, project string, id int) (entityName, entityType string, err error)`
  - `UpdateObservationEmbedding(ctx context.Context, id int, embedding []float32, version int16) error`
  - `SupersedeObservation(ctx context.Context, project, entityName, oldContent, newContent string, newConfidence *float64, newEmbedding []float32, embVersion int16, attr entity.Attribution) (oldID, newID int, err error)`
  - `ListActiveObservationsByEntity(ctx context.Context, project, entityName string) ([]entity.Observation, error)`
  - `MarkEntityEmbeddingsStale(ctx context.Context, project, entityName string) error`
- Produces on `usecase.MemoryUseCase`:
  - `WithEmbedTimeout(d time.Duration) *MemoryUseCase`
  - `WithMinSimilarity(v float64) *MemoryUseCase`
  - `SupersedeObservation(ctx context.Context, project, entityName, oldContent, newContent string, newConfidence *float64, attr ...entity.Attribution) (oldID, newID int, err error)`

- [ ] **Step 1: Write failing tests in `internal/usecase/temporal_dedup_test.go`**
  - `TestTemporalSoftDeleteHidesFromReads`: `DeleteObservation` & `DeleteObservationByContent` set `deleted_at IS NOT NULL` and `valid_until IS NOT NULL` (row still exists in DB), hidden from `ReadGraph`, `Export`, `GetEntityDetail`, `ListEntities`, `DashboardMetrics`, `ObservationByID`, and `memory_history` logs `observation_deleted`.
  - `TestTemporalSupersedeObservation`: replaces active fact atomically, old row gets `valid_until IS NOT NULL` + `superseded_by = newID`, new row gets `valid_from` + copied or overridden confidence, `memory_history` logs `observation_superseded`.
  - `TestTemporalSupersedeRejectsInactive` (Review Focus #4): superseding an already-superseded or soft-deleted row returns non-nil error and inserts no new row.
  - `TestTemporalAllObsRemovedEntityStillValid` (Review Focus #3): entity whose observations are all deleted/superseded still returns cleanly from `ReadGraph` and `GetEntityDetail` with empty `Observations`.
  - `TestDedupOnCreateAddAndImport`: duplicate active observations differing only in leading/trailing/internal whitespace are skipped across `CreateEntities`, `AddObservations`, and `Import` (and intra-batch duplicates); case-different identifiers (`"API"` vs `"api"`) remain distinct; whitespace-only observations are skipped.
  - `TestContextualEmbeddingAndCheckpointSkip`: spy embedder asserts `CreateEntities` batches non-checkpoint observations in 1 call formatted as `"[type] name: obs"`, skips `checkpoint`/`checkpoint_trail`, `AddObservations` contextualizes with existing entity type, `UpdateEntity` marks v1 and re-embeds when active count `<= 50` (and stays v1 when `> 50`).
  - `TestUpdateObservationEmbeddingNoHistory`: calling repo `UpdateObservationEmbedding` updates `embedding` and `embedding_version` without adding any `memory_history` row.

- [ ] **Step 2: Run tests to verify they fail**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/usecase -run 'TestTemporal|TestDedup|TestContextualEmbedding|TestUpdateObservationEmbedding'`
  Expected: FAIL (missing methods/behavior).

- [ ] **Step 3: Implement repository and usecase updates**
  - `internal/repository/memory.go`:
    - Add the 6 new interface methods and implementations.
    - Deduplicate incoming observations in `CreateEntities` and `AddObservations` against active rows (`deleted_at IS NULL AND valid_until IS NULL`) normalized via `normalizeObsText` (same trim + `strings.Fields` logic — extract shared helper or put in a small `internal/repository` helper matching `usecase.NormalizeObservationContent`, or pass/call `strings.Join(strings.Fields(s), " ")` directly to avoid circular imports). Skip blank strings. Write `embedding_version = 2` whenever `emb != nil` (default `1` if nil).
    - `CreateEntities(..., replaceObs=true)` keeps hard `DELETE FROM memory_observations WHERE entity_id = $1`.
    - `UpdateEntity`: check `memory_history` insert errors; if name or type changed, mark active observations `embedding_version = 1` inside the tx.
  - `internal/repository/observations.go`:
    - Soft-delete in `DeleteObservation` and `DeleteObservationByContent` (`UPDATE ... SET deleted_at = now(), valid_until = COALESCE(valid_until, now()) WHERE id = $1 AND deleted_at IS NULL`).
    - Content-based mutations (`DeleteObservationByContent`, `UpdateObservationByContent`, `SupersedeObservation`) match active rows with `ORDER BY o.created_at DESC, o.id DESC LIMIT 1`.
    - Implement `SupersedeObservation` atomically in a tx (copy old confidence when `newConfidence == nil`, set `valid_until` + `superseded_by` on old row, insert `observation_superseded` history).
    - Check and return errors on every `INSERT INTO memory_history`.
    - Update `embedding_version = 2` when `newEmbedding != nil` in `UpdateObservation` / `UpdateObservationByContent`.
  - `internal/repository/export.go`: filter active rows in `Export`; deduplicate active observations and skip blanks in `Import`; check `rows.Err()`.
  - `internal/repository/graph.go`, `stats.go`, `dashboard.go`, `history.go`: filter `o.deleted_at IS NULL AND o.valid_until IS NULL` in all active observation queries/joins (`ReadGraph`, `GetEntityDetail`, `ListEntities`, `ObservationByID`, `DashboardMetrics`, `GetTopEntities`, `GetRecentEntitiesByType`) and check `rows.Err()` after every `rows.Next()` loop.
  - `internal/usecase/memory.go`: add `embedTimeout` (default `15 * time.Second`), `minSimilarity` (default `0.42`), `WithEmbedTimeout`, `WithMinSimilarity`; use `u.embedTimeout` in `embedTexts`.
  - `internal/usecase/crud.go`:
    - `CreateEntities`: single batched `embedTexts` call across all non-checkpoint entities' non-blank observations (formatted with `gateway.FormatObservationForEmbedding`).
    - `AddObservations`: lookup `GetEntityType`, skip embedding if `gateway.IsInternalCheckpointType(typ)`, else contextualize.
    - `UpdateObservation` / `UpdateObservationByContent`: lookup entity `(name, type)` and contextualize (skip checkpoints).
    - `SupersedeObservation`: validate non-empty `newContent`, clamp `newConfidence`, lookup entity type, contextualize (skip checkpoints), call repo, publish `"observation_superseded"`.
    - `UpdateEntity`: after commit, if `u.embedder != nil`, `!gateway.IsInternalCheckpointType(et)`, and active obs count `<= 50`, best-effort re-embed each active obs via `UpdateObservationEmbedding`.

- [ ] **Step 4: Run tests to verify they pass**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/usecase -run 'TestTemporal|TestDedup|TestContextualEmbedding|TestUpdateObservationEmbedding|TestCRUD|TestEditByContent|TestHistory|TestConfidence|TestProjectIsolation'`
  Expected: PASS.

- [ ] **Step 5: Commit**
  ```bash
  git add internal/repository internal/usecase/memory.go internal/usecase/crud.go internal/usecase/temporal_dedup_test.go
  git commit -m "feat: add soft-delete, temporal superseding, deduplication, and repo hygiene"
  ```

---

### Task 4: RRF Hybrid Search, HNSW Iterative Scan, Batched Hydration & 1-Hop Graph Expansion

**Files:**
- Modify: `internal/repository/memory.go`
- Modify: `internal/repository/search.go`
- Create: `internal/repository/search_unit_test.go`
- Modify: `internal/usecase/search.go`

**Interfaces:**
- Consumes: Task 1 types (`SearchOptions`, `RelatedEntity`, `HistoricalObservation`, `SearchResult`), Task 2 indexes (`search_tsv`, `content_tsv`, `idx_observations_embedding_hnsw`, `gin_trgm_ops`).
- Produces:
  - `repository.MemoryRepository.SearchWithOptions(ctx context.Context, opts entity.SearchOptions, queryVec []float32) ([]entity.SearchResult, []int, error)` (existing `Search` delegates to `SearchWithOptions`).
  - `usecase.MemoryUseCase.SearchWithOptions(ctx context.Context, opts entity.SearchOptions) ([]entity.SearchResult, error)` (existing `Search` delegates to `SearchWithOptions`).
  - Pure package helpers in `internal/repository/search.go`: `searchTokens(query string) []string`, `escapeLike(s string) string`, `buildOrTSQuery(query string) string`, `shouldIncludeCheckpoints(opts entity.SearchOptions) bool`.

- [ ] **Step 1: Write failing unit & integration tests**
  - `internal/repository/search_unit_test.go`:
    - `TestSearchHelpers`: `searchTokens`, `escapeLike` (`"pg_hba"` → `"pg\\_hba"`, `"100%"` → `"100\\%"`, `"a\\b"` → `"a\\\\b"`), `buildOrTSQuery` (multi-word, deduped, punctuation/hyphen split, empty/punctuation-only → `""`), `shouldIncludeCheckpoints` (default false, `IncludeCheckpoints: true`, `EntityTypes: ["checkpoint"]`, `EntityTypes: ["task"]`).
  - Add integration assertions to `internal/usecase/search_behavior_test.go` (or verify against existing tests):
    - `TestSearchEmptyAndPunctuationQueries` (Review Focus #1): `""`, `"   "`, `"---"` return non-nil empty `[]entity.SearchResult{}` without error (lexical and hybrid).
    - `TestSearchWildcardIdentifiers` (Review Focus #2): searching `"pg_hba"` does NOT match `"pgXhba"`; searching `"100%"` does NOT match `"1000"`.

- [ ] **Step 2: Run tests to verify they fail**
  Run: `go test -v ./internal/repository -run TestSearchHelpers`
  Expected: FAIL (undefined helpers).

- [ ] **Step 3: Implement `SearchWithOptions` in `internal/repository/search.go` and `internal/usecase/search.go`**
  - Implement pure helpers: `searchTokens`, `escapeLike`, `buildOrTSQuery`, `shouldIncludeCheckpoints`, and lazy `sync.Once` `supportsIterativeScan(ctx)` probing `pg_settings WHERE name = 'hnsw.iterative_scan'`.
  - Short-circuit empty/whitespace queries immediately to `[]entity.SearchResult{}, []int{}, nil`.
  - Enforce `opts.Limit` default `20`, clamped to `[1, 100]`; `opts.ExpandHops` clamped to `[0, 1]`; `opts.MinSimilarity` fallback `0.42` if `<= 0`.
  - **2-step lexical channel**:
    - Step 1 (`lex_entity_ids`, capped at `candidateK * 3` where `candidateK = max(limit*4, 40)`): fast indexed matches across `e.search_tsv`, active `o.content_tsv` (`q_web`, `q_norm`, `q_or` when non-empty), escaped `LIKE '%' || escapeLike(tok) || '%' ESCAPE '\'` on `lower(e.name)` / `lower(o.content)`, and `similarity(lower(e.name), lower(btrim($query))) >= 0.35`.
    - Step 2 (only over candidate IDs): compute `combined_tsv` (`e.search_tsv || coalesce(string_agg(setweight(o.content_tsv, 'B'), ...), ''::tsvector)`) and `combined_haystack`, preserving full cross-field and cross-observation AND matching. Score full AND via `GREATEST(ts_rank(combined_tsv, q_web), ts_rank(combined_tsv, q_norm))`, OR-fallback via `0.35 * ts_rank(combined_tsv, q_or)`, `substr_hit` floor `0.20`, `trgm_hit` floor `0.15 * similarity`. Rank top `candidateK`.
  - **Semantic channel** (when `queryVec != nil`): run inside a transaction with `SET LOCAL hnsw.ef_search = 100` (and `SET LOCAL hnsw.iterative_scan = 'relaxed_order'` if supported); query `memory_observations o JOIN memory_entities e` directly `ORDER BY o.embedding <=> $vec LIMIT candidateK * 3`, keep `sim >= opts.MinSimilarity`, group by `entity_id` taking `MAX(sim)`, rank top `candidateK`.
  - **Fusion**: `rrf = COALESCE(1.0 / (60.0 + lex_rank), 0.0) + COALESCE(1.0 / (60.0 + sem_rank), 0.0) + exact_name_bonus (0.015)`. Multiply by `conf_factor` (active obs average, NULL→1.0) and bounded `recency_factor = 0.75 + 0.25 * exp(-age / (90 * 86400.0))`.
  - **Batched `fetchResults`**:
    - Query 1: active observations for `ANY($1::int[])`, ordered by per-observation relevance (lexical match DESC, cosine sim DESC NULLS LAST when `queryVec != nil`, `created_at DESC, id DESC`).
    - Query 2: incoming + outgoing relations where `from_entity_id = ANY($1) OR to_entity_id = ANY($1)`.
    - Query 3 (only if `opts.IncludeHistorical`): superseded observations (`valid_until IS NOT NULL AND deleted_at IS NULL`) for `ANY($1::int[])` ordered by `valid_until DESC, id DESC`, mapped to `SearchResult.HistoricalObservations`.
    - Query 4 (only if `opts.ExpandHops == 1`): 1-hop neighbors in same project, excluding primary IDs and checkpoints (unless `shouldIncludeCheckpoints`), capped at 3 neighbors/primary entity and 3 newest active obs/neighbor, mapped to `SearchResult.RelatedEntities`.
  - Check `rows.Err()` after every loop.
  - `internal/usecase/search.go`: add `SearchWithOptions` applying `u.minSimilarity` default, skipping `TouchAccessed` when `opts.IncludeHistorical` is true, and delegating `Search` to `SearchWithOptions`.

- [ ] **Step 4: Run tests to verify they pass**
  Run: `go test -v ./internal/repository -run TestSearchHelpers && DATABASE_URL=<pgvector-url> go test -v ./internal/usecase -run 'TestSearch|TestSemantic|TestReRank'`
  Expected: PASS.

- [ ] **Step 5: Commit**
  ```bash
  git add internal/repository/memory.go internal/repository/search.go internal/repository/search_unit_test.go internal/usecase/search.go internal/usecase/search_behavior_test.go
  git commit -m "feat(search): implement RRF hybrid search, HNSW iterative scan, batched hydration, and 1-hop expansion"
  ```

---

### Task 5: Targeted `SessionBootstrap`, Batched `GetRecentEntitiesByType` & Checkpoint-Free `GetTopEntities`

**Files:**
- Modify: `internal/repository/memory.go`
- Modify: `internal/repository/graph.go`
- Modify: `internal/usecase/checkpoint.go`
- Modify: `internal/usecase/session_bootstrap_test.go`

**Interfaces:**
- Produces on `repository.MemoryRepository`:
  - `GetEntitiesByNames(ctx context.Context, project string, names []string) ([]entity.Entity, error)`
  - `GetOpenTasks(ctx context.Context, project string) ([]entity.Entity, error)`

- [ ] **Step 1: Add failing test assertions in `internal/usecase/session_bootstrap_test.go`**
  - Verify `SessionBootstrap` excludes `checkpoint` and `checkpoint_trail` from `res.TopEntities`.
  - Verify `res.OpenTasks` excludes tasks with active `"status: done"` observation, includes tasks whose `"status: done"` observation was soft-deleted, and ignores unrelated entities.
  - Verify `GetRecentEntitiesByType` returns active observations only (batched).

- [ ] **Step 2: Run tests to verify they fail**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/usecase -run 'TestSessionBootstrap|TestSaveCheckpoint'`
  Expected: FAIL (checkpoints still appear in `TopEntities`).

- [ ] **Step 3: Implement targeted queries & batching**
  - `internal/repository/graph.go`:
    - `GetTopEntities`: exclude `entity_type IN ('checkpoint', 'checkpoint_trail')`, filter active observations, use bounded recency `[0.75, 1.0]` (90d), reuse batched `fetchResults` (with `nil` queryVec, `expand_hops = 0`).
    - `GetRecentEntitiesByType`: replace per-entity observation loop with single batched `ANY($1::int[])` query filtering active observations; check `rows.Err()`.
    - Implement `GetEntitiesByNames` (active obs batched) and `GetOpenTasks` (`entity_type = 'task'` with `NOT EXISTS` active observation matching `ILIKE '%status: done%'`, active obs batched).
  - `internal/usecase/checkpoint.go`: replace `u.repo.ReadGraph(ctx, project)` with `u.repo.GetEntitiesByNames(ctx, project, []string{activeName, trailName})` and `u.repo.GetOpenTasks(ctx, project)`.

- [ ] **Step 4: Run tests to verify they pass**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/usecase -run 'TestSessionBootstrap|TestSaveCheckpoint'`
  Expected: PASS.

- [ ] **Step 5: Commit**
  ```bash
  git add internal/repository/memory.go internal/repository/graph.go internal/usecase/checkpoint.go internal/usecase/session_bootstrap_test.go
  git commit -m "perf(bootstrap): replace ReadGraph with targeted queries and exclude checkpoints from top entities"
  ```

---

### Task 6: MCP Tools, Graceful `ChatUseCase` Shutdown, HTTP Timeouts & Safe Contextual Backfill

**Files:**
- Modify: `internal/delivery/mcp/inputs.go`
- Modify: `internal/delivery/mcp/handlers_memory.go`
- Modify: `internal/delivery/mcp/server.go`
- Modify: `internal/delivery/mcp/handlers_test.go`
- Modify: `internal/usecase/chat.go`
- Modify: `cmd/server/main.go`
- Modify: `cmd/server/backfill_test.go`

**Interfaces:**
- Consumes: Task 1 (`config.SemanticMinSimilarity`, `config.EmbedTimeout`, `gateway.CurrentEmbeddingVersion`, `gateway.FormatObservationForEmbedding`), Task 3 (`SupersedeObservation`, `UpdateObservationEmbedding`, `WithEmbedTimeout`, `WithMinSimilarity`), Task 4 (`SearchWithOptions`).
- Produces:
  - MCP tool `memory_supersede_observation` with `SupersedeObservationInput`.
  - Updated `SearchInput` with optional `IncludeHistorical bool` (`json:"include_historical,omitempty"`) and `ExpandHops int` (`json:"expand_hops,omitempty"`).
  - `usecase.NewChatUseCaseWithContext(ctx context.Context, llm gateway.LLMClient, memUC *MemoryUseCase) *ChatUseCase`.

- [ ] **Step 1: Extend tests in `internal/delivery/mcp/handlers_test.go` and `cmd/server/backfill_test.go`**
  - `handlers_test.go`: test `handleSearch` with `IncludeHistorical: true` & `ExpandHops: 1`, and `handleSupersedeObservation` replacing an active observation.
  - `backfill_test.go`: extend `TestRunBackfill` (using a recording embedder) to assert:
    - rows with `embedding IS NULL` AND rows with `embedding_version = 1` are upgraded to `embedding_version = 2`,
    - input sent to embedder uses `"[entity_type] entity_name: content"` format,
    - `checkpoint` and `checkpoint_trail` rows are skipped (remain NULL),
    - soft-deleted / superseded rows are skipped,
    - zero `observation_updated` rows are written to `memory_history`.

- [ ] **Step 2: Run tests to verify they fail**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/delivery/mcp ./cmd/server`
  Expected: FAIL (missing tool/fields/backfill upgrade).

- [ ] **Step 3: Implement delivery, shutdown, timeout, and backfill changes**
  - `internal/delivery/mcp/inputs.go`: add `IncludeHistorical`, `ExpandHops` to `SearchInput`; add `SupersedeObservationInput`.
  - `internal/delivery/mcp/handlers_memory.go`: update `handleSearch` to call `h.uc.SearchWithOptions`; add `handleSupersedeObservation`.
  - `internal/delivery/mcp/server.go`: register `memory_supersede_observation` and update `memory_search` description to mention optional `include_historical` and `expand_hops`.
  - `internal/usecase/chat.go`: add `NewChatUseCaseWithContext(ctx, llm, memUC)` using `time.NewTicker(cleanupInterval)` + `select { case <-ticker.C: ... case <-ctx.Done(): return }`; keep `NewChatUseCase` delegating with `context.Background()`.
  - `cmd/server/main.go`:
    - Create shutdown `ctx, stop := signal.NotifyContext(...)` before constructing `chatUC` so `NewChatUseCaseWithContext(ctx, llmClient, memUC)` shuts down cleanly.
    - Configure `memUC := usecase.NewMemoryUseCase(memRepo, embedder, bus).WithEmbedTimeout(cfg.EmbedTimeout).WithMinSimilarity(cfg.SemanticMinSimilarity)`.
    - Set `ReadHeaderTimeout: 10 * time.Second` and `IdleTimeout: 120 * time.Second` on `http.Server` (no short `WriteTimeout`).
    - Update `runBackfill` to select active non-checkpoint rows where `(o.embedding IS NULL OR o.embedding_version < $1) AND o.id > $2 ORDER BY o.id LIMIT $3`, format via `gateway.FormatObservationForEmbedding`, call `repo.UpdateObservationEmbedding`, and check `rows.Err()`.

- [ ] **Step 4: Run tests to verify they pass**
  Run: `DATABASE_URL=<pgvector-url> go test -v ./internal/delivery/mcp ./cmd/server ./internal/delivery/http`
  Expected: PASS.

- [ ] **Step 5: Commit**
  ```bash
  git add internal/delivery/mcp internal/usecase/chat.go cmd/server
  git commit -m "feat: expose temporal/graph MCP tools, graceful chat eviction, HTTP timeouts, and contextual backfill"
  ```

---

### Task 7: Retrieval Evaluation Suite & Full Regression Verification

**Files:**
- Create: `internal/usecase/retrieval_eval_test.go`

**Interfaces:**
- Consumes: All tasks 1–6 end-to-end against `pgvector/pgvector:pg17`.
- Produces: Deterministic retrieval quality benchmark & regression suite.

- [ ] **Step 1: Create `internal/usecase/retrieval_eval_test.go`**
  - Implement a controlled `evalEmbedder` mapping curated strings to unit vectors with realistic `bge-m3`-like cosine similarities (`0.82` true match, `0.32` unrelated background noise, `0.0` orthogonal).
  - Write tests asserting all remaining Spec Section 9 scenarios:
    1. Noise rejection (`0.32 < 0.42` excluded and `last_accessed_at` remains NULL).
    2. RRF exact identifier win (`"pg_hba"`, `"embedded-postgres"`, `"Sekoolah.id"` beat cosine `0.38` unrelated entity).
    3. Cross-field & cross-observation AND match (`"PostgresNotes pg_hba"`).
    4. Multi-word OR fallback (2 of 3 words match).
    5. Entity name trigram fuzzy match (`"PostgrsNotes"` → `"PostgresNotes"`).
    6. Evergreen 120-day-old strong match outranks 1-day-old weak match.
    7. Exact entity name bonus ranks exact match #1.
    8. Checkpoint exclusion default & inclusion with `IncludeCheckpoints: true` / `EntityTypes: ["checkpoint"]`.
    9. Superseding visible in `HistoricalObservations` (not `Observations`) when `IncludeHistorical: true`; soft-deleted hidden in both; `TouchAccessed` skipped when `IncludeHistorical: true`.
    10. 1-hop graph expansion (`ExpandHops: 1` returns `relatedEntities`, capped at 3, excludes primaries & checkpoints; `ExpandHops: 0` leaves `RelatedEntities` empty).
    11. Curated mini-corpus benchmark asserting `Recall@3 == 1.0` and `MRR >= 0.85`.
    12. `EXPLAIN` query sanity verifying hybrid search executes cleanly with `SET LOCAL hnsw.iterative_scan = 'relaxed_order'` (when supported) and indexes exist.

- [ ] **Step 2: Run full test suites & static checks**
  - Unit tests without DB: `go test -race ./... && go vet ./...`
  - Full integration + eval suite against `pgvector/pgvector:pg17` (start an ephemeral container if none is running locally, then stop/remove it after verifying):
    `DATABASE_URL=<pgvector-url> go test -v -race ./... && go vet ./...`
  - Expected: All tests PASS with zero races and zero `go vet` warnings.

- [ ] **Step 3: Commit**
  ```bash
  git add internal/usecase/retrieval_eval_test.go
  git commit -m "test(eval): add deterministic retrieval quality evaluation suite"
  ```
