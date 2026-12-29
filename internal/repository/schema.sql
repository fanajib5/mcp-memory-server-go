-- MCP Memory Server schema
-- Knowledge graph: entities + observations + relations
-- Idempotent: safe to re-run on every startup (EnsureSchema runs the whole file).

-- ---- Lookup: registered entity types (feature #3) ----
-- Seeded BEFORE the entities FK so 'concept' (the column default) always exists.
CREATE TABLE IF NOT EXISTS memory_entity_types (
    name TEXT PRIMARY KEY
);
INSERT INTO memory_entity_types (name) VALUES
    ('project'), ('person'), ('decision'), ('tool'), ('concept'), ('place'),
    ('task'), ('checkpoint'), ('checkpoint_trail')
ON CONFLICT (name) DO NOTHING;

-- ---- Entities (feature #1: project_id isolation) ----
-- Identity is the composite (project_id, name), so the same name can exist in
-- different projects. Fresh installs get this shape from CREATE TABLE; existing
-- installs (created by an older schema with a standalone name UNIQUE) are migrated
-- by the idempotent ALTERs below.
CREATE TABLE IF NOT EXISTS memory_entities (
    id           SERIAL PRIMARY KEY,
    project_id   TEXT NOT NULL DEFAULT 'default',
    name         TEXT NOT NULL,
    entity_type  TEXT NOT NULL DEFAULT 'concept',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_entities_project_name UNIQUE (project_id, name)
);

-- Migrations for installs created by an older schema (no-ops on a fresh table):
ALTER TABLE memory_entities ADD COLUMN IF NOT EXISTS project_id TEXT NOT NULL DEFAULT 'default';
ALTER TABLE memory_entities DROP CONSTRAINT IF EXISTS memory_entities_name_key;
-- Add the composite UNIQUE only if missing (checking pg_constraint is more reliable
-- than trapping duplicate_object, since ADD CONSTRAINT ... UNIQUE raises 42P07).
DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'uq_entities_project_name') THEN
        ALTER TABLE memory_entities ADD CONSTRAINT uq_entities_project_name UNIQUE (project_id, name);
    END IF;
END $$;

-- FK: entity_type must be a registered type. Added after seeding the lookup.
-- (ON UPDATE CASCADE lets you rename a type; ON DELETE defaults to RESTRICT so a
--  type in use cannot be dropped. Fails on existing rows with unregistered types —
--  safe here because the project is pre-deployment with no data.)
DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'fk_entity_type') THEN
        ALTER TABLE memory_entities
            ADD CONSTRAINT fk_entity_type FOREIGN KEY (entity_type)
            REFERENCES memory_entity_types(name) ON UPDATE CASCADE;
    END IF;
END $$;

ALTER TABLE memory_entities ADD COLUMN IF NOT EXISTS tags TEXT[] DEFAULT '{}';
CREATE INDEX IF NOT EXISTS idx_entities_project ON memory_entities (project_id);
CREATE INDEX IF NOT EXISTS idx_entities_tags ON memory_entities USING GIN (tags);

-- ---- Observations ----
CREATE TABLE IF NOT EXISTS memory_observations (
    id           SERIAL PRIMARY KEY,
    entity_id    INTEGER NOT NULL REFERENCES memory_entities(id) ON DELETE CASCADE,
    content      TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---- Relations ----
-- No project_id column: a relation's project is derived from its from/to entities.
-- All queries therefore JOIN memory_entities to scope by project.
CREATE TABLE IF NOT EXISTS memory_relations (
    id               SERIAL PRIMARY KEY,
    from_entity_id   INTEGER NOT NULL REFERENCES memory_entities(id) ON DELETE CASCADE,
    to_entity_id     INTEGER NOT NULL REFERENCES memory_entities(id) ON DELETE CASCADE,
    relation_type    TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (from_entity_id, to_entity_id, relation_type)
);

CREATE INDEX IF NOT EXISTS idx_relations_from ON memory_relations (from_entity_id);
CREATE INDEX IF NOT EXISTS idx_relations_to ON memory_relations (to_entity_id);

-- Keep updated_at fresh
CREATE OR REPLACE FUNCTION touch_updated_at() RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_touch_entities ON memory_entities;
CREATE TRIGGER trg_touch_entities
    BEFORE UPDATE ON memory_entities
    FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

-- ---- AI Memory Quality (Phase 1) ----
-- confidence: per-observation AI keyakinan (0.0-1.0, nullable NULL=netral).
--   Scoring treatas NULL as 1.0 via COALESCE.
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS confidence REAL;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS source TEXT;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS session_id TEXT;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS agent_label TEXT;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;

-- last_accessed_at: per-entity decay tracking (nullable NULL=belum pernah di-access,
--   fallback ke created_at untuk hitung umur). Computed-on-read decay, no scheduler.
ALTER TABLE memory_entities ADD COLUMN IF NOT EXISTS last_accessed_at TIMESTAMPTZ;

-- ---- AI Memory Quality (Phase 2: pgvector semantic search) ----
-- Requires pgvector (image: pgvector/pgvector:pg17) and pg_trgm for fuzzy search.
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- embedding: per-observation semantic vector (nullable NULL=belum di-embed/backfill).
--   Semantic path ignores NULL rows; lexical path unaffected.
--   Dimension 1024 matches the default model bge-m3.
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS embedding vector(1024);

-- Resize existing embedding columns to 1024 (e.g. legacy installs created at
-- 768-dim for nomic-embed-text). Old vectors are model-specific and cannot be
-- converted, so they are NULLed first; the index is dropped because ALTER COLUMN
-- TYPE rebuilds it and the old index was dimension-specific. Re-embed afterward
-- with: mcp-memory-server -backfill-embeddings
DO $$
DECLARE cur_type text;
BEGIN
    SELECT format_type(a.atttypid, a.atttypmod) INTO cur_type
    FROM pg_attribute a
    WHERE a.attrelid = 'memory_observations'::regclass
      AND a.attname = 'embedding';
    IF cur_type IS NOT NULL AND cur_type <> 'vector(1024)' THEN
        DROP INDEX IF EXISTS idx_observations_embedding;
        DROP INDEX IF EXISTS idx_observations_embedding_hnsw;
        UPDATE memory_observations SET embedding = NULL;
        ALTER TABLE memory_observations ALTER COLUMN embedding TYPE vector(1024);
    END IF;
END $$;

-- Replace legacy ivfflat index with HNSW while preserving existing embeddings.
DROP INDEX IF EXISTS idx_observations_embedding;
CREATE INDEX IF NOT EXISTS idx_observations_embedding_hnsw
    ON memory_observations USING hnsw (embedding vector_cosine_ops)
    WITH (m = 16, ef_construction = 64);

-- ---- Retrieval Quality & Temporal Graph ----
-- Bi-temporal validity, embedding versioning, and generated FTS vector on observations.
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS valid_from TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS valid_until TIMESTAMPTZ;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS superseded_by INTEGER REFERENCES memory_observations(id) ON DELETE SET NULL;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS embedding_version SMALLINT NOT NULL DEFAULT 1;
ALTER TABLE memory_observations ADD COLUMN IF NOT EXISTS content_tsv tsvector
    GENERATED ALWAYS AS (to_tsvector('simple', coalesce(content, ''))) STORED;

-- Maintained via trigger instead of GENERATED ALWAYS AS because array_to_string
-- is marked STABLE rather than IMMUTABLE in PostgreSQL.
ALTER TABLE memory_entities ADD COLUMN IF NOT EXISTS search_tsv tsvector;

CREATE OR REPLACE FUNCTION update_entity_search_tsv() RETURNS TRIGGER AS $$
BEGIN
    NEW.search_tsv :=
        setweight(to_tsvector('simple', coalesce(NEW.name, '')), 'A') ||
        setweight(to_tsvector('simple', coalesce(array_to_string(NEW.tags, ' '), '')), 'A');
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_entities_search_tsv ON memory_entities;
CREATE TRIGGER trg_entities_search_tsv
    BEFORE INSERT OR UPDATE OF name, tags ON memory_entities
    FOR EACH ROW EXECUTE FUNCTION update_entity_search_tsv();

-- One-time idempotent backfill for existing rows without bumping updated_at.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM memory_entities WHERE search_tsv IS NULL) THEN
        ALTER TABLE memory_entities DISABLE TRIGGER trg_touch_entities;
        UPDATE memory_entities
        SET search_tsv =
            setweight(to_tsvector('simple', coalesce(name, '')), 'A') ||
            setweight(to_tsvector('simple', coalesce(array_to_string(tags, ' '), '')), 'A')
        WHERE search_tsv IS NULL;
        ALTER TABLE memory_entities ENABLE TRIGGER trg_touch_entities;
    END IF;
END $$;

-- Drop obsolete indexes replaced by search_tsv / content_tsv GIN indexes.
DROP INDEX IF EXISTS idx_entities_name_trgm;
DROP INDEX IF EXISTS idx_observations_content_fts;

-- B-Tree indexes for observation joins, active-row filtering, and entity browsing.
CREATE INDEX IF NOT EXISTS idx_observations_entity_id
    ON memory_observations (entity_id);
CREATE INDEX IF NOT EXISTS idx_observations_entity_active
    ON memory_observations (entity_id, created_at DESC)
    WHERE deleted_at IS NULL AND valid_until IS NULL;
CREATE INDEX IF NOT EXISTS idx_entities_project_type_updated
    ON memory_entities (project_id, entity_type, updated_at DESC);

-- GIN FTS and trigram indexes for hybrid lexical candidate generation.
CREATE INDEX IF NOT EXISTS idx_entities_search_tsv
    ON memory_entities USING GIN (search_tsv);
CREATE INDEX IF NOT EXISTS idx_observations_content_tsv
    ON memory_observations USING GIN (content_tsv);
CREATE INDEX IF NOT EXISTS idx_entities_name_trgm_ops
    ON memory_entities USING GIN (lower(name) gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_observations_content_trgm_ops
    ON memory_observations USING GIN (lower(content) gin_trgm_ops);

-- ---- Observation Versioning ----
-- Append-only audit trail. Populated by repo methods (application-level, in tx).
CREATE TABLE IF NOT EXISTS memory_history (
    id BIGSERIAL PRIMARY KEY,
    project_id TEXT NOT NULL DEFAULT 'default',
    entity_id INT,
    entity_name TEXT NOT NULL,
    observation_id INT,
    action TEXT NOT NULL,
    old_value TEXT,
    new_value TEXT,
    confidence REAL,
    source TEXT,
    session_id TEXT,
    agent_label TEXT,
    happened_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE memory_history ADD COLUMN IF NOT EXISTS project_id TEXT NOT NULL DEFAULT 'default';
ALTER TABLE memory_history ADD COLUMN IF NOT EXISTS source TEXT;
ALTER TABLE memory_history ADD COLUMN IF NOT EXISTS session_id TEXT;
ALTER TABLE memory_history ADD COLUMN IF NOT EXISTS agent_label TEXT;

CREATE INDEX IF NOT EXISTS idx_history_entity ON memory_history (entity_name, happened_at DESC);
CREATE INDEX IF NOT EXISTS idx_history_project_happened ON memory_history (project_id, happened_at DESC);
