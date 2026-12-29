# Design: Memory Retrieval Quality, Temporal Graph, Performance, and Code Hygiene (Option B)

Date: 2026-12-29
Status: APPROVED
Scope: `mcp-memory-server-go` (PostgreSQL 17 + pgvector + pg_trgm + Ollama `bge-m3`)

---

## 1. Intent & Why

Users occasionally receive **wrong, noisy, or stale memory results** during `memory_search` and `memory_session_bootstrap`. Auditing the current codebase against established agent-memory architectures and database best practices (**Zep/Graphiti** bi-temporal knowledge graphs, **Mem0** hybrid retrieval & deduplication, **HippoRAG** 1-hop graph expansion, **Anthropic Contextual Retrieval**, **BGE-M3** cosine similarity distributions, and **pgvector 0.8** HNSW iterative scans) revealed concrete root causes across retrieval quality, temporal modeling, PostgreSQL indexing, and code reliability:

### Current Codebase Gaps

1. **Hybrid score scale mismatch & overly permissive cosine floor** ([search.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/search.go#L105-L120)):
   - Current formula: `(ts_rank * 0.3 + sem_score * 0.7) * avg_conf * recency` with `sem_score >= 0.2`.
   - PostgreSQL `ts_rank` typically outputs `0.01–0.10` (and substring fallback is hardcoded to `0.05`), whereas `bge-m3` produces cosine similarity `0.25–0.40` even for unrelated text. An exact keyword match (`0.06 * 0.3 = 0.018`) loses by >13x to weak semantic noise (`0.35 * 0.7 = 0.245`).
2. **Contextless embeddings** ([crud.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/usecase/crud.go#L16-L43), [main.go](file:///home/faiqn/code/personal/mcp-memory-server-go/cmd/server/main.go#L171-L178)):
   - Only raw observation text is embedded (e.g., `"Default port is 5433"`), omitting entity name and type. Observations across entities collide in vector space.
3. **Rigid lexical query & unindexed runtime `tsvector`** ([search.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/search.go#L30-L60)):
   - `plainto_tsquery` is strictly conjunctive (AND): one missing word in a multi-word query drops lexical score to zero, forcing fallback to noisy semantic scores.
   - `to_tsvector('simple', e.name || ' ' || string_agg(o.content, ' '))` is computed at query time, completely bypassing the GIN indexes defined in `schema.sql`.
4. **Misconfigured `ivfflat` & full-scan `LATERAL` vector lookup** ([schema.sql](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/schema.sql#L140-L143), [search.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/search.go#L111-L115)):
   - `idx_observations_embedding` uses `ivfflat (lists = 100)` created on an empty table, causing degenerate k-means centroids and silent recall collapse.
   - The `LATERAL max(1 - (o2.embedding <=> $6::vector))` subquery executes per aggregated entity instead of using an ANN index scan.
5. **Aggressive decay & positive feedback loop on wrong hits** ([search.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/search.go#L34), [usecase/search.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/usecase/search.go#L41-L45)):
   - `exp(-age / 30d)` multiplies a 90-day-old evergreen fact by `e^-3 ≈ 0.05` (a 95% penalty), letting trivial recent notes outrank critical older decisions.
   - `TouchAccessed` bumps `last_accessed_at` for every returned hit, reinforcing low-relevance noise that happened to sneak past `sem_score >= 0.2`.
6. **Search pollution from internal checkpoint entities** ([checkpoint.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/usecase/checkpoint.go#L47-L88), [graph.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/graph.go#L17-L34)):
   - Internal `checkpoint` and `checkpoint_trail` entities pollute `memory_search` and `GetTopEntities` results.
7. **Missing deduplication, unused `deleted_at`, no temporal invalidation, and no graph expansion**:
   - Identical observations can be inserted repeatedly via `CreateEntities`, `AddObservations`, and `Import`.
   - `memory_observations.deleted_at` exists in `schema.sql` but is never written or filtered.
   - Outdated facts cannot be superseded cleanly without destroying audit history or losing their inactive state.
   - Related 1-hop neighbor context is not retrievable during `memory_search`.
8. **N+1 queries, full-graph bootstrap, and missing FK index**:
   - `fetchResults` executes 3 SQL queries per matched entity (60 queries for `limit=20`).
   - `GetRecentEntitiesByType` executes 1 SQL query per decision entity.
   - `SessionBootstrap` calls `ReadGraph(project)` just to retrieve the active checkpoint, trail, and open tasks.
   - `memory_observations(entity_id)` has no B-Tree index.
9. **Code reliability & hygiene gaps**:
   - Swallowed `tx.Exec` errors when writing `memory_history` ([observations.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/observations.go#L35-L37), [memory.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/repository/memory.go#L271-L275)) can leave PostgreSQL transactions silently aborted.
   - Missing `rows.Err()` checks after `rows.Next()` loops across repository files.
   - `ChatUseCase.evictStaleSessions` goroutine sleeps in an infinite loop without shutdown context ([chat.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/usecase/chat.go#L41-L52)).
   - Hardcoded `embedTimeout = 5 * time.Second` ([usecase/memory.go](file:///home/faiqn/code/personal/mcp-memory-server-go/internal/usecase/memory.go#L21)).
   - `config.EntityTypes()` omits `task` (and differs from `chat_tools.go`'s duplicated literal list).
   - `http.Server` in `cmd/server/main.go` lacks `ReadHeaderTimeout` and `IdleTimeout`.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- Replace scale-mismatched linear fusion with **Reciprocal Rank Fusion (RRF)** combining indexed lexical search (FTS + exact identifier + trigram fuzzy) and HNSW semantic search with a calibrated `bge-m3` similarity floor.
- Adopt **contextual embeddings** (`[<type>] <entity_name>: <observation>`) with versioned incremental backfill (`embedding_version`) so search never loses existing vectors during rollout.
- Introduce **bounded recency scoring** (`[0.75, 1.0]`, 90-day decay constant) and exclude internal `checkpoint` / `checkpoint_trail` entities from general search and `top_entities` by default.
- Enforce **soft-delete**, add **temporal validity** (`valid_from`, `valid_until`, `superseded_by`) with a `memory_supersede_observation` tool and optional `include_historical` search mode.
- Add **opt-in 1-hop graph expansion** (`expand_hops: 0 | 1`) to `memory_search` and order observations within each returned entity by query relevance.
- Deduplicate normalized identical active observations on write and import.
- Eliminate N+1 queries, replace `ReadGraph` in `SessionBootstrap` with targeted queries, and ensure PostgreSQL uses HNSW + GIN FTS + trigram + B-Tree indexes.
- Fix swallowed history errors, unchecked `rows.Err()`, goroutine leak, hardcoded timeout, duplicated entity-type list, and missing HTTP server timeouts.
- Ship unit tests and a deterministic retrieval evaluation suite (`Recall@3`, `MRR`, noise rejection, evergreen-vs-fresh, temporal superseding, deduplication, 1-hop expansion, and query-plan sanity).

### Non-Goals
- Adding new infrastructure services or containers beyond existing PostgreSQL (`pgvector/pgvector:pg17`) and Ollama (`bge-m3`).
- Running an LLM call on every write or search (write-time conflict reconciliation and LLM reranking belong to a future Option C).
- Adding a cross-encoder reranker model (e.g., `bge-reranker-v2-m3`) due to VPS CPU/RAM budget.
- Redesigning OAuth flows or Web UI visual styling.

### Anti-Goals
- Breaking existing MCP tool names, required arguments, or default JSON response shapes for existing callers.
- Wiping or NULLing existing `embedding` rows during startup schema migration (search must remain operational until `-backfill-embeddings` finishes).
- Breaking `go test ./...` when `DATABASE_URL` is unset (integration tests must continue skipping cleanly).
- Setting a short `http.Server.WriteTimeout` that terminates long-lived SSE `/events` or streamable `/mcp` connections.

---

## 3. Constraints & Compatibility

- **Runtime**: Single Go 1.26 binary deployed on Coolify with PostgreSQL 17 (`pgvector/pgvector:pg17`) and optional Ollama (`bge-m3`, 1024-dim).
- **Migrations**: All schema changes live in `internal/repository/schema.sql`, executed idempotently by `EnsureSchema` on startup.
- **Backward Compatibility**:
  - `MemoryUseCase.Search(ctx, project, query, limit, filterParams ...[]string)` signature stays intact and delegates to `MemoryUseCase.SearchWithOptions(ctx, entity.SearchOptions)`.
  - `memory_search` JSON output omits `relatedEntities` when `expand_hops` is `0` (`omitempty`).
  - `memory_update_observation` / `UpdateObservation` retains in-place edit semantics so Web UI edit-by-ID and `TestHistoryObservationEdit` continue passing unchanged; temporal superseding is added via `memory_supersede_observation` (and `MemoryUseCase.SupersedeObservation`).
  - When `OLLAMA_URL` is unset or Ollama fails/times out, writes proceed without embeddings and searches gracefully fall back to the indexed lexical channel.
- **No Unapproved Dependencies**: No new Go modules required.

---

## 4. Database Schema & Indexing (`internal/repository/schema.sql`)

### Extensions
```sql
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
```

### `memory_observations` Changes
All columns added with `ADD COLUMN IF NOT EXISTS`:
- `valid_from TIMESTAMPTZ NOT NULL DEFAULT now()`
- `valid_until TIMESTAMPTZ` (`NULL` = currently valid)
- `superseded_by INTEGER REFERENCES memory_observations(id) ON DELETE SET NULL`
- `embedding_version SMALLINT NOT NULL DEFAULT 1`
- `content_tsv tsvector GENERATED ALWAYS AS (to_tsvector('simple', coalesce(content, ''))) STORED`
- Existing `deleted_at TIMESTAMPTZ` is now actively enforced: an **active** observation satisfies `deleted_at IS NULL AND valid_until IS NULL`.

### `memory_entities` Changes
- `search_tsv tsvector` column maintained by a `BEFORE INSERT OR UPDATE OF name, tags` trigger (using a trigger instead of `GENERATED ALWAYS AS` because PostgreSQL marks `array_to_string` as `STABLE`, not `IMMUTABLE`):
  ```sql
  NEW.search_tsv :=
      setweight(to_tsvector('simple', coalesce(NEW.name, '')), 'A') ||
      setweight(to_tsvector('simple', coalesce(array_to_string(NEW.tags, ' '), '')), 'A');
  ```
- One-time idempotent backfill on startup:
  ```sql
  UPDATE memory_entities
  SET search_tsv =
      setweight(to_tsvector('simple', coalesce(name, '')), 'A') ||
      setweight(to_tsvector('simple', coalesce(array_to_string(tags, ' '), '')), 'A')
  WHERE search_tsv IS NULL;
  ```
  Note: disable/avoid bumping `updated_at` during this one-time migration backfill by checking inside the migration or running the `search_tsv` update before/without modifying `updated_at` (e.g. a dedicated trigger `trg_entities_search_tsv` fires only on `name`/`tags` changes, and the migration temporarily disables `trg_touch_entities` around the `UPDATE ... WHERE search_tsv IS NULL` if rows exist — only executes the block when `EXISTS (SELECT 1 FROM memory_entities WHERE search_tsv IS NULL)`).

### Index Strategy
- **Replace legacy `ivfflat` with HNSW** (idempotent):
  ```sql
  DROP INDEX IF EXISTS idx_observations_embedding;
  CREATE INDEX IF NOT EXISTS idx_observations_embedding_hnsw
      ON memory_observations USING hnsw (embedding vector_cosine_ops)
      WITH (m = 16, ef_construction = 64);
  ```
  Existing embeddings are preserved intact during the index swap. *(Designer call: `m = 16, ef_construction = 64` balances recall and RAM footprint for personal-to-mid-sized VPS datasets.)*
- **B-Tree indexes**:
  - `idx_observations_entity_id ON memory_observations (entity_id)`
  - `idx_observations_entity_active ON memory_observations (entity_id, created_at DESC) WHERE deleted_at IS NULL AND valid_until IS NULL`
  - `idx_entities_project_type_updated ON memory_entities (project_id, entity_type, updated_at DESC)`
- **GIN FTS & Trigram indexes**:
  - `DROP INDEX IF EXISTS idx_entities_name_trgm;` (legacy misnamed FTS index)
  - `DROP INDEX IF EXISTS idx_observations_content_fts;` (replaced by generated `content_tsv` index)
  - `idx_entities_search_tsv ON memory_entities USING GIN (search_tsv)`
  - `idx_observations_content_tsv ON memory_observations USING GIN (content_tsv)`
  - `idx_entities_name_trgm_ops ON memory_entities USING GIN (lower(name) gin_trgm_ops)`
  - `idx_observations_content_trgm_ops ON memory_observations USING GIN (lower(content) gin_trgm_ops)`

---

## 5. Contextual Embedding & Safe Backfill

### Format & Version (`internal/gateway/embedding.go`)
- `const CurrentEmbeddingVersion int16 = 2`
- `func FormatObservationForEmbedding(entityType, entityName, content string) string`
  Returns `fmt.Sprintf("[%s] %s: %s", entityType, entityName, content)`.
  Empty `entityType` falls back to `"concept"`; whitespace around `entityName` and `content` is trimmed.
- **Skip internal checkpoint types**: observations belonging to entities with `entity_type IN ('checkpoint', 'checkpoint_trail')` are **not** embedded on write (`CreateEntities`, `AddObservations`) or during `-backfill-embeddings`. *(Designer call: avoids CPU-Ollama latency on every `SaveCheckpoint` and keeps the HNSW index focused on knowledge facts; explicit `include_checkpoints: true` / `entity_types: ["checkpoint"]` queries remain searchable via the lexical channel.)*

### Write Paths (`internal/usecase/crud.go`)
- **Batch embedding in `CreateEntities`**: collect contextualized texts for all non-checkpoint entities' non-duplicate observations into a single `embedTexts` call instead of calling Ollama once per entity. Store each vector with `embedding_version = CurrentEmbeddingVersion`.
- **`AddObservations`**: resolve the entity's `entity_type` (via a lightweight repo lookup `GetEntityType(ctx, project, entityName)`, defaulting to `"concept"` if the entity does not exist yet). If the entity type is `checkpoint` or `checkpoint_trail`, skip embedding; otherwise embed contextualized observations and store with `embedding_version = CurrentEmbeddingVersion`.
- **`UpdateObservation` / `UpdateObservationByContent`**: resolve the owning entity's `(name, entity_type)` so non-checkpoint updated observations receive a contextualized v2 embedding.
- **`SupersedeObservation`**: resolve the owning entity's `(name, entity_type)`, embed the replacement observation contextually (unless checkpoint type), and store with `embedding_version = CurrentEmbeddingVersion`.
- **`UpdateEntity` (rename or type change)**:
  - Always mark active observations of that entity `embedding_version = 1` inside the transaction when name or type actually changes.
  - After commit, if the embedder is configured, the new entity type is not `checkpoint`/`checkpoint_trail`, and the entity has `<= 50` active observations, best-effort re-embed them synchronously with the new contextual prefix and update `embedding_version = 2`. Entities with `> 50` active observations stay at `embedding_version = 1` to be picked up by `-backfill-embeddings`.

### Safe Backfill (`cmd/server/main.go`)
- Query active observations where `e.entity_type NOT IN ('checkpoint', 'checkpoint_trail') AND (o.embedding IS NULL OR o.embedding_version < $1) AND o.id > $2 ORDER BY o.id LIMIT $3`, joining `memory_entities` to fetch `e.entity_type`, `e.name`, and `e.project_id`.
- Embed `gateway.FormatObservationForEmbedding(p.entityType, p.entityName, p.content)` in batches of 50.
- Write via a dedicated repository method `UpdateObservationEmbedding(ctx context.Context, id int, embedding []float32, version int16) error` that updates only `embedding` and `embedding_version` — **without** inserting spurious `observation_updated` rows into `memory_history` and **without** changing `content` or `valid_from`.
- Preserves the `id > $lastID` cursor termination guarantee tested by `TestRunBackfill`.

### Timeout Configuration (`internal/config/config.go`, `internal/usecase/memory.go`)
- Add `EMBED_TIMEOUT_SECONDS` (default `15`, minimum `1`). *(Designer call: raised from hardcoded 5s to 15s because CPU-only Ollama `bge-m3` batches frequently exceed 5s during cold loads while remaining bounded for interactive requests.)*
- Pass `cfg.EmbedTimeout` into `NewMemoryUseCase` (or via a small setter/option so existing test constructors default to `15 * time.Second` without breaking call sites).

---

## 6. Hybrid RRF Search, Recency, Noise Control & 1-Hop Expansion

### Domain Types (`internal/entity/export.go`)
```go
type SearchOptions struct {
    Project            string
    Query              string
    Limit              int      // default 20, clamped to [1, 100]
    EntityTypes        []string
    TagsAny            []string
    IncludeHistorical  bool
    IncludeCheckpoints bool
    ExpandHops         int      // 0 or 1 (values > 1 clamped to 1, < 0 to 0)
    MinSimilarity      float64  // default from config SEMANTIC_MIN_SIMILARITY (0.42)
}

type RelatedEntity struct {
    Name         string   `json:"name"`
    Type         string   `json:"type"`
    Relation     string   `json:"relation"`
    Observations []string `json:"observations,omitempty"`
}

type HistoricalObservation struct {
    Content      string  `json:"content"`
    ValidFrom    string  `json:"validFrom"`
    ValidUntil   string  `json:"validUntil"`
    SupersededBy *int    `json:"supersededBy,omitempty"`
}

// SearchResult adds two optional fields (omitted when unused):
// RelatedEntities        []RelatedEntity         `json:"relatedEntities,omitempty"`
// HistoricalObservations []HistoricalObservation `json:"historicalObservations,omitempty"`
```

### Internal Checkpoint Exclusion
- By default, `Search` and `GetTopEntities` exclude entities where `entity_type IN ('checkpoint', 'checkpoint_trail')`.
- Exception: in `Search`, checkpoints are included when `opts.IncludeCheckpoints == true` **OR** `opts.EntityTypes` explicitly includes `"checkpoint"` or `"checkpoint_trail"`.

### pgvector 0.8 Iterative Scan Guard
- On repository initialization (or lazily via `sync.Once`), probe whether `pg_settings` contains `hnsw.iterative_scan`.
- When running `searchHybrid`, execute inside a read-only transaction (`tx.Begin` / `ROLLBACK` or `COMMIT`):
  - If supported: `SET LOCAL hnsw.iterative_scan = 'relaxed_order';`
  - Always: `SET LOCAL hnsw.ef_search = 100;`
- This prevents the over-filtering trap on restrictive `project_id`, `entity_type`, `tags`, and active-observation filters while staying safe if run against an older pgvector build.

### Candidate Channels (`candidateK = max(limit * 4, 40)`)

#### 1. Lexical Channel (`lex_candidates`)
Uses a two-step indexed strategy so GIN indexes are used while **preserving cross-field and cross-observation AND matching** (e.g., `"MIS-APAR redis"` or `"PostgresNotes pg_hba"`):

**Step 1 — Fast indexed candidate generation** (`lex_entity_ids`, capped generously at `candidateK * 3` before scoring):
An entity enters the candidate pool if it matches any of:
- `e.search_tsv @@ q_web` or `e.search_tsv @@ q_norm` or `e.search_tsv @@ q_or` (uses `idx_entities_search_tsv` GIN),
- any active observation `o.content_tsv @@ q_web` or `o.content_tsv @@ q_norm` or `o.content_tsv @@ q_or` (uses `idx_observations_content_tsv` GIN),
- `lower(e.name) LIKE '%' || escapeLike(tok) || '%' ESCAPE '\'` or any active `lower(o.content) LIKE '%' || escapeLike(tok) || '%' ESCAPE '\'` for any literal query token `tok` (uses `idx_entities_name_trgm_ops` / `idx_observations_content_trgm_ops` GIN when `len(tok) >= 3`),
- `similarity(lower(e.name), lower(btrim($query))) >= 0.35` (uses `idx_entities_name_trgm_ops` GIN; handles minor typos in entity names).

*(Note: `escapeLike(s)` escapes `\`, `%`, and `_` so identifier underscores like `pg_hba` match literally rather than acting as single-character SQL wildcards.)*

**Step 2 — Per-entity cross-field scoring** (computed only over the candidate entities from Step 1):
- Query forms:
  - `q_web`: `websearch_to_tsquery('simple', $query)`
  - `q_norm`: `plainto_tsquery('simple', regexp_replace($query, '\W+', ' ', 'g'))` (handles hyphen/underscore variants like `embedded-postgres` vs `embedded_postgres`)
  - `q_or`: Go helper `buildOrTSQuery(query)` extracts alphanumeric tokens and joins them with ` | ` for `to_tsquery('simple', $q_or)` (e.g., `"foo bar baz"` → `"foo | bar | baz"`), scored at `0.35×` of full AND match so partial multi-word queries still surface below full matches without collapsing to zero.
- Combined per-entity document (only built for candidate rows, not the whole table):
  - `combined_tsv = e.search_tsv || coalesce(string_agg(setweight(o.content_tsv, 'B'), ...), ''::tsvector)` (using PostgreSQL `tsvector` concatenation — note: `setweight` on `o.content_tsv` is weight `'B'`, keeping `e.search_tsv` at `'A'` = 2× priority over observations).
  - `combined_haystack = lower(e.name || ' ' || coalesce(string_agg(o.content, ' '), ''))`.
  - `substr_hit`: every lowercase whitespace-delimited token from `searchTokens(query)` occurs in `combined_haystack` (via `strpos` on the small candidate set, preserving cross-field/cross-observation identifier queries like `"PostgresNotes pg_hba"`).
- `lex_score`:
  - Full AND match via `q_web` or `q_norm` on `combined_tsv`: `GREATEST(ts_rank(combined_tsv, q_web), ts_rank(combined_tsv, q_norm))` (note: PostgreSQL `ts_rank` assigns higher default weight to `'A'` entity name/tags than `'B'` observation text).
  - Else OR-fallback match via `q_or`: `0.35 * ts_rank(combined_tsv, q_or)`.
  - `substr_hit` floor: `GREATEST(..., 0.20)`.
  - `trgm_hit` floor/bonus: `GREATEST(..., 0.15 * similarity(lower(e.name), lower(btrim($query))))`.
- Rank candidates descending by `lex_score` (`ROW_NUMBER() OVER (ORDER BY lex_score DESC, e.id DESC)`), limited to `candidateK`.

#### 2. Semantic Channel (`sem_candidates`, active when `queryVec != nil`)
- Queries `memory_observations o JOIN memory_entities e ON e.id = o.entity_id` directly using `ORDER BY o.embedding <=> $vec LIMIT candidateK * 3` so PostgreSQL uses `idx_observations_embedding_hnsw` (with `hnsw.iterative_scan = 'relaxed_order'`).
- Filters `o.embedding IS NOT NULL`, active validity (or `IncludeHistorical`), project/type/tags, and checkpoint exclusion.
- Computes `sim = 1 - (o.embedding <=> $vec)`, keeps only rows with `sim >= opts.MinSimilarity` (default **`0.42`**, env `SEMANTIC_MIN_SIMILARITY`). *(Designer call: `0.42` sits in the empirical valley between BGE-M3 unrelated text noise `< 0.35–0.40` and genuine semantic overlap.)*
- Groups by `entity_id` taking `MAX(sim) AS sem_score`, ranks descending (`ROW_NUMBER() OVER (ORDER BY sem_score DESC, entity_id DESC)`), limited to `candidateK`.

### Reciprocal Rank Fusion & Final Score (`k = 60`)
```sql
rrf_score =
    COALESCE(1.0 / (60.0 + l.lex_rank), 0.0) +
    COALESCE(1.0 / (60.0 + s.sem_rank), 0.0) +
    CASE WHEN lower(e.name) = lower(btrim($query)) THEN 0.035 ELSE 0.0 END

conf_factor    = COALESCE(avg(COALESCE(o.confidence, 1.0)), 1.0)  -- active obs (or included scope)
recency_factor = 0.75 + 0.25 * exp(-extract(epoch FROM (now() - coalesce(e.last_accessed_at, e.created_at))) / (90 * 86400.0))
final_score    = rrf_score * conf_factor * recency_factor
```
- Notice the scale properties:
  - Rank #1 in lexical-only gets `1/61 ≈ 0.0164`; rank #1 in semantic-only gets `0.0164`; rank #1 in **both** gets `0.0328`. Exact identifier hits can no longer be drowned out by weak semantic noise.
  - Exact entity name match adds `0.035`, ensuring `"MIS-APAR"` always surfaces `MIS-APAR` at the top (even against a fresh dual-channel hit when the exact-named entity is lexical-only and at minimum `0.75` recency: `(1/61 + 0.035) * 0.75 = 0.03854 > 2/61 = 0.03279`).
  - `recency_factor` is bounded to `[0.75, 1.0]` with a 90-day time constant: a 1-year-old critical decision retains `≥ 0.75` of its relevance score instead of collapsing to `0.00001`.
  - `conf_factor` preserves `TestReRankByConfidence`: high-confidence (`1.0`) outranks low-confidence (`0.1`) for identical matches.

### `TouchAccessed`
- Only entities returned by `Search` are touched. Because the semantic floor (`0.42`) and lexical match rules already eliminate unrelated noise, only genuine matches refresh `last_accessed_at`.
- Also guard: skip `TouchAccessed` when `opts.IncludeHistorical == true` (historical auditing should not artificially boost old entities' recency).

### Observation Ordering & Active vs. Historical Separation
- `SearchResult.Observations` **always** contains only active observations (`deleted_at IS NULL AND valid_until IS NULL`), ordered by:
  - In lexical mode: observations matching the query (FTS/substring) first by match score DESC, then `created_at DESC, id DESC`.
  - In hybrid mode: observations ordered by per-observation relevance (`lexical_match DESC`, `cosine_sim DESC NULLS LAST`), then `created_at DESC, id DESC`.
- When `IncludeHistorical` is `true`, superseded observations (`valid_until IS NOT NULL AND deleted_at IS NULL`) are returned separately in `SearchResult.HistoricalObservations` (each carrying `Content`, `ValidFrom`, `ValidUntil`, `SupersededBy`), ordered by `valid_until DESC, id DESC`. When `IncludeHistorical` is `false`, `HistoricalObservations` is omitted (`omitempty`), keeping existing JSON responses unchanged and letting callers distinguish current vs. superseded facts unambiguously. *(Designer call.)*

### 1-Hop Graph Expansion (`expand_hops = 1`)
- Default: `0` (opt-in to keep context windows lean). *(Designer call.)*
- When `opts.ExpandHops == 1` and primary results are non-empty:
  - Execute **one** batched SQL query finding direct incoming and outgoing neighbors of all primary entity IDs within the same `project_id` (for cross-project searches, neighbors share their primary entity's `project_id` via `fe.project_id = te.project_id`), excluding:
    - entities already in the primary result set,
    - `checkpoint` and `checkpoint_trail` entities (unless `IncludeCheckpoints` is true).
  - Cap at **3 neighbors per primary entity** (ordered by `last_accessed_at DESC NULLS LAST, updated_at DESC, id DESC`).
  - Include up to **3 newest active observations** per neighbor in `RelatedEntity.Observations`, and formatted edge `"A --REL--> B"` in `RelatedEntity.Relation`.

### MCP Tool Schema Changes (`internal/delivery/mcp/`)
- `SearchInput` adds two optional fields:
  - `IncludeHistorical bool` (`json:"include_historical,omitempty"`)
  - `ExpandHops int` (`json:"expand_hops,omitempty"`, `0` or `1`)
- New MCP tool `memory_supersede_observation`:
  - Input: `project`, `entityName`, `oldContent`, `newContent`, `newConfidence` (optional), `source`, `session_id`, `agent_label`.
  - Returns confirmation message with old and new observation IDs.

---

## 7. Temporal Invalidation, Soft-Delete & Deduplication

### Observation Normalization & Deduplication (`internal/usecase/normalize.go`, `internal/repository/memory.go`, `internal/repository/export.go`)
- Helper `NormalizeObservationContent(s string) string`: trims leading/trailing whitespace and collapses runs of internal whitespace (`strings.Fields` joined by single space). **Case-sensitive** so distinct identifier/acronym casing is preserved. *(Designer call.)*
- On `CreateEntities`, `AddObservations`, and `Import`:
  - Load the set of normalized active observation texts already on the target entity within the transaction.
  - Skip inserting any observation whose normalized text already exists in that active set (or earlier in the same incoming batch).
  - Write-time deduplication only: startup migrations do **not** silently delete or modify pre-existing duplicate rows in production.
  - `Import` continues returning accurate `EntitiesCreated` / `RelationsCreated` counts without failing on duplicates.
  - Note: blank/whitespace-only observations are skipped on write.
- For content-matching mutations (`DeleteObservationByContent`, `UpdateObservationByContent`, `SupersedeObservation`): add `ORDER BY o.created_at DESC, o.id DESC LIMIT 1` so pre-existing duplicate rows (if any) resolve deterministically to the newest active row.

### Soft-Delete (`internal/repository/observations.go`)
- `DeleteObservation(ctx, project, id)` and `DeleteObservationByContent(ctx, project, entityName, content)`:
  - Match only active rows (`o.deleted_at IS NULL`).
  - Perform `UPDATE memory_observations SET deleted_at = now(), valid_until = COALESCE(valid_until, now()) WHERE id = $1 AND deleted_at IS NULL`.
  - Insert `observation_deleted` into `memory_history` and check the error.
- `CreateEntities(..., replaceObs=true)` (used only by `SaveCheckpoint` to replace `<project>:checkpoint:active`): retains hard `DELETE FROM memory_observations WHERE entity_id = $1` so repeated checkpoint saves never accumulate dead rows.

### Temporal Superseding (`SupersedeObservation`)
- Runs inside a single DB transaction:
  1. Locate active observation matching `(project, entityName, oldContent)` with `deleted_at IS NULL AND valid_until IS NULL`. Return a descriptive error if not found.
  2. Insert new observation with `content = newContent`, `valid_from = now()`, `confidence` (uses `newConfidence` if provided, else copies old observation's confidence), contextual embedding v2, and attribution fields (`source`, `session_id`, `agent_label`).
  3. Update old observation: `SET valid_until = now(), superseded_by = $newID WHERE id = $oldID`.
  4. Insert `memory_history` entry with `action = 'observation_superseded'`, `old_value = oldContent`, `new_value = newContent`, `observation_id = newID`, and attribution. Return error if insert fails.

### Active-Row Filtering Across All Read Queries
Every read query must filter `o.deleted_at IS NULL AND o.valid_until IS NULL` (unless `SearchOptions.IncludeHistorical` is true):
- `repository/search.go`: `Search` (active unless `IncludeHistorical`; deleted rows are always excluded from `Search` even with `IncludeHistorical` — `IncludeHistorical` surfaces superseded observations, not deleted ones).
- `repository/graph.go`: `ReadGraph`, `GetTopEntities`, `GetRecentEntitiesByType`, `GetEntitiesByNames`, `GetOpenTasks`.
- `repository/export.go`: `Export`.
- `repository/stats.go`: `GetEntityDetail`, `ListEntities`, `ObservationByID`.
- `repository/dashboard.go`: `DashboardMetrics`.

*(Designer call: `IncludeHistorical: true` returns active + superseded (`valid_until IS NOT NULL AND deleted_at IS NULL`) observations, while keeping soft-deleted (`deleted_at IS NOT NULL`) observations hidden from search.)*

---

## 8. Performance & Code Hygiene

### Eliminating N+1 & Full-Graph Loads
1. **`fetchResults` (`repository/search.go`)**:
   - Collect all matched `ids` into a slice.
   - Query #1: batch-fetch observations for `entity_id = ANY($1::int[])` (ordered by relevance/recency per Section 6).
   - Query #2: batch-fetch relations where `from_entity_id = ANY($1::int[]) OR to_entity_id = ANY($1::int[])` joined to both entities.
   - Query #3 (only when `expand_hops == 1`): batch-fetch up to 3 1-hop neighbors per primary entity and their top 3 active observations.
   - Reduces 60 queries (for `limit=20`) down to 2 queries (or 3 with `expand_hops=1`).
2. **`GetRecentEntitiesByType` (`repository/graph.go`)**:
   - Batch-fetch active observations for all matching decision entity IDs with `WHERE entity_id = ANY($1::int[]) AND deleted_at IS NULL AND valid_until IS NULL`.
3. **`SessionBootstrap` (`usecase/checkpoint.go`)**:
   - Replace `ReadGraph(ctx, project)` with two focused repository methods:
     - `GetEntitiesByNames(ctx, project, []string{activeName, trailName})`
     - `GetOpenTasks(ctx, project)` (SQL filters `entity_type = 'task'` and excludes tasks that have an active observation matching `ilike '%status: done%'`, with active observations batch-loaded).
   - Never loads unrelated entities, observations, or relations on session start.

### Code Hygiene Fixes
1. **History write errors**: check and return errors on every `INSERT INTO memory_history` in `repository/observations.go` and `repository/memory.go`.
2. **`rows.Err()` checks**: verify `rows.Err()` after every `rows.Next()` loop across `repository/*.go` (`search.go`, `graph.go`, `export.go`, `history.go`, `stats.go`, `dashboard.go`) and `cmd/server/main.go`.
3. **`ChatUseCase` goroutine shutdown** (`internal/usecase/chat.go`, `cmd/server/main.go`):
   - Replace `time.Sleep(cleanupInterval)` loop with `time.NewTicker(cleanupInterval)` + `select { case <-ticker.C: ... case <-ctx.Done(): return }`.
   - Accept `ctx context.Context` (or add `NewChatUseCaseWithContext(ctx, llm, memUC)` while keeping `NewChatUseCase` delegating with `context.Background()` if needed, passing the shutdown `ctx` from `main.go`).
4. **HTTP server timeouts** (`cmd/server/main.go`):
   - Set `ReadHeaderTimeout: 10 * time.Second` and `IdleTimeout: 120 * time.Second` on `http.Server`. Do **not** set a short `WriteTimeout` so SSE `/events` and streamable `/mcp` streams stay alive.
5. **Single source of truth for entity types** (`internal/config/config.go`, `internal/usecase/chat_tools.go`):
   - Update `config.EntityTypes()` to return `[]string{"project", "person", "decision", "tool", "concept", "place", "task"}` (the user-facing types; `checkpoint` and `checkpoint_trail` are internal).
   - Reuse `config.EntityTypes()` in `usecase/chat_tools.go`.
6. **New config env vars** (`internal/config/config.go`):
   - `SEMANTIC_MIN_SIMILARITY` (float64, default `0.42`, valid range `(0, 1]`).
   - `EMBED_TIMEOUT_SECONDS` (int, default `15`, valid range `>= 1`).
7. **Chat tool update**:
   - Note: `chat_tools.go` exposes `memory_search`; keep its existing behavior working seamlessly via `memUC.Search`.

---

## 9. Verification & Evaluation Strategy

### Unit Tests (No DB Required)
- `internal/gateway/embedding_test.go`: `FormatObservationForEmbedding` formatting, trimming, empty-type fallback.
- `internal/usecase/normalize_test.go`: `NormalizeObservationContent` whitespace collapsing.
- `internal/repository/search_unit_test.go`: `searchTokens`, `escapeLike` (escaping `\`, `%`, `_`), `buildOrTSQuery` (punctuation, empty, Unicode/non-alnum, deduplicated tokens), `rrf`/`recency` bounds sanity.
- `internal/config/config_test.go`: parsing & fallback bounds for `SEMANTIC_MIN_SIMILARITY` and `EMBED_TIMEOUT_SECONDS`.

### Integration Tests (`DATABASE_URL` pointing to `pgvector/pgvector:pg17`)
- All existing test suites must stay green: `cmd/server`, `internal/repository`, `internal/usecase`, `internal/delivery/mcp`, `internal/delivery/http`.
- Update `internal/repository/schema_test.go` to verify new columns (`valid_from`, `valid_until`, `superseded_by`, `embedding_version`, `content_tsv`, `search_tsv`), `pg_trgm` extension, HNSW index, and B-Tree/GIN indexes.
- Add `internal/usecase/retrieval_eval_test.go`:
  - Uses a deterministic controlled embedder mapping curated test sentences to known unit vectors with realistic `bge-m3`-like cosine similarities (`0.82` true semantic match, `0.32` unrelated background noise, `0.0` orthogonal).
  - Asserts:
    1. **Noise rejection**: observation with cosine `0.32` (< `0.42`) is NOT returned and does NOT get `last_accessed_at` bumped.
    2. **RRF precision**: exact identifier match (`"pg_hba"`, `"embedded-postgres"`, `"Sekoolah.id"`) beats a cosine-`0.38` unrelated entity and surfaces at rank #1.
    3. **Multi-word OR fallback**: query where 2 of 3 words match still retrieves the relevant entity.
    4. **Entity name trigram fuzzy match**: minor typo (e.g., `"PostgrsNotes"` → `"PostgresNotes"`) still resolves.
    5. **Evergreen vs fresh recency**: 120-day-old strong match outranks 1-day-old weak match.
    6. **Exact name bonus**: searching an entity's exact name ranks it #1.
    7. **Checkpoint exclusion**: `checkpoint` and `checkpoint_trail` do not appear in default `Search` or `GetTopEntities`, but appear when `IncludeCheckpoints: true` or `EntityTypes: ["checkpoint"]`.
    8. **Temporal superseding & soft-delete**: superseded observation is hidden in default `Search`/`ReadGraph`/`Export`/`GetEntityDetail`, appears in `SearchResult.HistoricalObservations` (not mixed into `Observations`) when `IncludeHistorical: true`, and soft-deleted observation stays hidden in both.
    9. **Deduplication**: inserting identical/whitespace-variant active observations on the same entity via `CreateEntities`, `AddObservations`, or `Import` stores only one row; case-different identifiers remain distinct.
    10. **1-hop graph expansion**: `ExpandHops: 1` returns `relatedEntities` (max 3 per entity, excluding primaries & checkpoints); `ExpandHops: 0` omits `relatedEntities`.
    11. **Retrieval benchmark metrics**: curated mini-corpus (including cross-field queries like `"PostgresNotes pg_hba"`) asserting `Recall@3 == 1.0` and `MRR >= 0.85`.
    12. **Safe backfill**: `runBackfill` upgrades `embedding_version = 1` rows to `2` with contextual text, skips `checkpoint`/`checkpoint_trail` rows, and writes zero `observation_updated` history entries.
- Verify `EXPLAIN` plan sanity on search queries (confirming index definitions exist and `searchHybrid` executes cleanly with `SET LOCAL hnsw.iterative_scan = 'relaxed_order'`).

### Manual Post-Deploy Checklist (Coolify)
1. Deploy updated binary (`EnsureSchema` runs idempotently, preserves existing vectors, swaps to HNSW, populates `search_tsv`).
2. Run one-time backfill to upgrade existing embeddings to contextual v2:
   ```bash
   ./mcp-memory-server -backfill-embeddings
   ```
3. Verify `/health`, MCP `memory_search`, `memory_supersede_observation`, and `memory_session_bootstrap`.

---

## 10. Designer Calls Summary

These sensible defaults were chosen during design so the user can review/adjust them while approving:
1. `expand_hops` defaults to `0` (opt-in) to avoid bloating LLM context windows on every search.
2. `checkpoint` and `checkpoint_trail` entities are excluded by default from `memory_search` and `GetTopEntities` (still accessible via explicit `entity_types` or `include_checkpoints`).
3. `SEMANTIC_MIN_SIMILARITY` defaults to `0.42` (configurable via env).
4. `EMBED_TIMEOUT_SECONDS` defaults to `15` (configurable via env; raised from hardcoded `5s`).
5. Bounded recency factor `[0.75, 1.0]` with a 90-day exponential decay constant (replaces unbounded 30-day decay).
6. `memory_update_observation` keeps in-place edit semantics (preserving UI edit & existing tests); temporal superseding is exposed via the new `memory_supersede_observation` tool.
7. `IncludeHistorical: true` surfaces superseded (`valid_until IS NOT NULL AND deleted_at IS NULL`) observations in a dedicated optional `SearchResult.HistoricalObservations` field (keeping `Observations` strictly active so callers never mix current and outdated facts), while soft-deleted (`deleted_at IS NOT NULL`) observations stay excluded.
8. HNSW parameters `m = 16, ef_construction = 64` with `ef_search = 100` and `hnsw.iterative_scan = 'relaxed_order'`.
9. Deduplication compares `NormalizeObservationContent` (trim + collapse whitespace, **case-sensitive**) at write/import time only, without silently deleting pre-existing duplicate rows during startup migrations. Content-based mutations target the newest active match (`ORDER BY o.created_at DESC, o.id DESC LIMIT 1`).
10. Internal `checkpoint` and `checkpoint_trail` entities skip embedding on write and during `-backfill-embeddings` (saving Ollama CPU latency and HNSW memory); explicit `include_checkpoints: true` / `entity_types: ["checkpoint"]` queries remain searchable lexically.
11. `idx_observations_content_trgm_ops` accelerates candidate discovery using escaped `LIKE '%' || escapeLike(tok) || '%' ESCAPE '\'`; full cross-field/cross-observation AND matching is preserved in Step 2 of the lexical channel over candidate rows.
