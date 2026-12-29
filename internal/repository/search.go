// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"mcp-memory-server/internal/entity"
)

const (
	defaultSearchLimit    = 20
	maxSearchLimit        = 100
	defaultMinSimilarity  = 0.42
	minCandidateK         = 40
	maxNeighborsPerEntity = 3
)

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// searchTokens splits a query into lowercase literal-substring fallback tokens.
// Split on whitespace only: punctuation stays attached so identifier forms like
// "pg_hba" or "pg_hba.conf" match stored text literally.
func searchTokens(query string) []string {
	fields := strings.Fields(strings.ToLower(query))
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// escapeLike escapes LIKE pattern metacharacters (\, %, _) using backslash as
// the escape character so literal identifiers match without acting as wildcards.
func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}

func buildLikePatterns(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	patterns := make([]string, len(tokens))
	for i, tok := range tokens {
		patterns[i] = "%" + escapeLike(tok) + "%"
	}
	return patterns
}

// buildOrTSQuery extracts lowercased Unicode alphanumeric tokens, deduplicates
// them in first-seen order, and joins them with " | " for to_tsquery('simple', ...).
// Returns "" when the query contains no alphanumeric tokens.
func buildOrTSQuery(query string) string {
	parts := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(parts) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(parts))
	dedup := make([]string, 0, len(parts))
	for _, p := range parts {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		dedup = append(dedup, p)
	}
	return strings.Join(dedup, " | ")
}

func shouldIncludeCheckpoints(opts entity.SearchOptions) bool {
	if opts.IncludeCheckpoints {
		return true
	}
	for _, t := range opts.EntityTypes {
		if t == "checkpoint" || t == "checkpoint_trail" {
			return true
		}
	}
	return false
}

// hasNonZeroNorm reports whether v has a positive, finite Euclidean norm.
// Zero, NaN, or Inf vectors are skipped on the semantic path because pgvector
// cosine distance produces NaN for zero-norm vectors.
func hasNonZeroNorm(v []float32) bool {
	var sum float64
	for _, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
		sum += f * f
	}
	return sum > 0 && !math.IsInf(sum, 0)
}

// supportsIterativeScan probes pg_settings inside a throwaway transaction after
// loading the vector extension library, because pgvector registers hnsw.* GUCs
// lazily when the shared library loads on a session.
// Errors (including canceled contexts) are not latched so later calls retry.
func (r *postgresMemory) supportsIterativeScan(ctx context.Context) bool {
	r.iterativeScanMu.Lock()
	defer r.iterativeScanMu.Unlock()
	if r.iterativeScanProbed {
		return r.iterativeScanOK
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		log.Printf("search: probe hnsw.iterative_scan begin failed: %v", err)
		return false
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var dummy string
	if err := tx.QueryRow(ctx, `SELECT '[0]'::vector::text`).Scan(&dummy); err != nil {
		log.Printf("search: probe hnsw.iterative_scan vector load failed: %v", err)
		return false
	}
	var supported bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_settings WHERE name = 'hnsw.iterative_scan')`).Scan(&supported); err != nil {
		log.Printf("search: probe hnsw.iterative_scan query failed: %v", err)
		return false
	}
	r.iterativeScanOK = supported
	r.iterativeScanProbed = true
	return r.iterativeScanOK
}

// buildSearchSQL builds the two-step indexed lexical + optional HNSW semantic
// RRF query.
//
// Params:
//
//	$1 project ("" = all), $2 query, $3 entityTypes, $4 tagsAny,
//	$5 tokens, $6 likePatterns, $7 orTSQuery, $8 includeCheckpoints,
//	$9 includeHistorical, $10 candidateK, $11 limit,
//	[$12 vecStr, $13 minSimilarity when withSemantic == true].
func buildSearchSQL(withSemantic bool) string {
	var b strings.Builder
	b.WriteString(`
		WITH q_forms AS NOT MATERIALIZED (
			SELECT websearch_to_tsquery('simple', $2) AS q_web,
			       plainto_tsquery('simple', regexp_replace($2, '\W+', ' ', 'g')) AS q_norm,
			       CASE WHEN $7 <> '' THEN to_tsquery('simple', $7) ELSE NULL::tsquery END AS q_or
		),
		lex_entity_ids AS (
			SELECT id
			FROM (
				-- Branch 1: indexable entity FTS + trigram match (kept free of unnest LIKE so GIN BitmapOr applies).
				SELECT e.id,
				       CASE
				           WHEN lower(e.name) = lower(btrim($2))
				             OR e.search_tsv @@ qf.q_web
				             OR e.search_tsv @@ qf.q_norm THEN 0
				           ELSE 2
				       END AS prio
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
				      -- Pair pg_trgm '%' operator (GIN trigram index pushdown) with explicit similarity >= 0.35
				      -- so idx_entities_name_trgm_ops can be used while keeping the floor explicit.
				      OR (
				          lower(e.name) % lower(btrim($2))
				          AND similarity(lower(e.name), lower(btrim($2))) >= 0.35
				      )
				  )
				UNION ALL
				-- Branch 2: literal LIKE fallback on entity name (isolated so it does not disable BitmapOr above).
				SELECT e.id,
				       CASE
				           WHEN lower(e.name) = lower(btrim($2)) THEN 0
				           ELSE 2
				       END AS prio
				FROM memory_entities e
				WHERE ($1 = '' OR e.project_id = $1)
				  AND (COALESCE(array_length($3::text[], 1), 0) = 0 OR e.entity_type = ANY($3::text[]))
				  AND (COALESCE(array_length($4::text[], 1), 0) = 0 OR e.tags && $4::text[])
				  AND ($8::bool OR e.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
				  AND EXISTS (
				      SELECT 1 FROM unnest($6::text[]) AS pat
				      WHERE lower(e.name) LIKE pat ESCAPE '\'
				  )
				UNION ALL
				-- Branch 3: indexable observation FTS match (full AND = prio 1, partial OR = prio 3).
				SELECT o.entity_id AS id,
				       CASE
				           WHEN o.content_tsv @@ qf.q_web
				             OR o.content_tsv @@ qf.q_norm THEN 1
				           ELSE 3
				       END AS prio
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
				  )
				UNION ALL
				-- Branch 4: literal LIKE fallback on observation content (prio 3, isolated from FTS GIN scan).
				SELECT o.entity_id AS id,
				       3 AS prio
				FROM memory_observations o
				JOIN memory_entities e ON e.id = o.entity_id
				WHERE o.deleted_at IS NULL
				  AND ($9::bool OR o.valid_until IS NULL)
				  AND ($1 = '' OR e.project_id = $1)
				  AND (COALESCE(array_length($3::text[], 1), 0) = 0 OR e.entity_type = ANY($3::text[]))
				  AND (COALESCE(array_length($4::text[], 1), 0) = 0 OR e.tags && $4::text[])
				  AND ($8::bool OR e.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
				  AND EXISTS (
				      SELECT 1 FROM unnest($6::text[]) AS pat
				      WHERE lower(o.content) LIKE pat ESCAPE '\'
				  )
			) u
			GROUP BY id
			ORDER BY MIN(prio) ASC, id DESC
			LIMIT $10::int * 3
		),
		lex_docs AS (
			SELECT e.id,
			       e.name,
			       coalesce(e.search_tsv, ''::tsvector) ||
			           setweight(to_tsvector('simple', coalesce(string_agg(o.content, ' '), '')), 'B') AS combined_tsv,
			       lower(e.name || ' ' || coalesce(string_agg(o.content, ' '), '')) AS combined_haystack
			FROM lex_entity_ids l
			JOIN memory_entities e ON e.id = l.id
			LEFT JOIN memory_observations o
			    ON o.entity_id = e.id
			   AND o.deleted_at IS NULL
			   AND ($9::bool OR o.valid_until IS NULL)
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
			SELECT id,
			       lex_score,
			       ROW_NUMBER() OVER (ORDER BY lex_score DESC, id DESC) AS lex_rank
			FROM lex_scored
			WHERE lex_score > 0
			ORDER BY lex_score DESC, id DESC
			LIMIT $10::int
		),`)

	if withSemantic {
		b.WriteString(`
		sem_raw AS (
			SELECT o.entity_id,
			       1 - (o.embedding <=> $12::vector) AS sim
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
			SELECT entity_id AS id,
			       MAX(sim) AS sem_score
			FROM sem_raw
			WHERE sim <> 'NaN'::float8
			  AND sim >= $13::float8
			GROUP BY entity_id
		),
		sem_candidates AS (
			SELECT id,
			       sem_score,
			       ROW_NUMBER() OVER (ORDER BY sem_score DESC, id DESC) AS sem_rank
			FROM sem_grouped
			ORDER BY sem_score DESC, id DESC
			LIMIT $10::int
		),
		fused AS (
			SELECT COALESCE(l.id, s.id) AS id,
			       l.lex_rank,
			       s.sem_rank
			FROM lex_candidates l
			FULL OUTER JOIN sem_candidates s ON s.id = l.id
		)`)
	} else {
		b.WriteString(`
		fused AS (
			SELECT id,
			       lex_rank,
			       NULL::bigint AS sem_rank
			FROM lex_candidates
		)`)
	}

	b.WriteString(`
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
		LIMIT $11::int`)

	return b.String()
}

func (r *postgresMemory) Search(ctx context.Context, project, query string, limit int, queryVec []float32, entityTypes []string, tagsAny []string) ([]entity.SearchResult, []int, error) {
	return r.SearchWithOptions(ctx, entity.SearchOptions{
		Project:     project,
		Query:       query,
		Limit:       limit,
		EntityTypes: entityTypes,
		TagsAny:     tagsAny,
	}, queryVec)
}

func (r *postgresMemory) SearchWithOptions(ctx context.Context, opts entity.SearchOptions, queryVec []float32) ([]entity.SearchResult, []int, error) {
	if strings.TrimSpace(opts.Query) == "" {
		return []entity.SearchResult{}, []int{}, nil
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultSearchLimit
	} else if opts.Limit > maxSearchLimit {
		opts.Limit = maxSearchLimit
	}
	if opts.ExpandHops < 0 {
		opts.ExpandHops = 0
	} else if opts.ExpandHops > 1 {
		opts.ExpandHops = 1
	}
	if opts.MinSimilarity <= 0 || math.IsNaN(opts.MinSimilarity) {
		opts.MinSimilarity = defaultMinSimilarity
	}

	candidateK := max(opts.Limit*4, minCandidateK)
	tokens := searchTokens(opts.Query)
	likePatterns := buildLikePatterns(tokens)
	orTSQuery := buildOrTSQuery(opts.Query)
	includeCheckpoints := shouldIncludeCheckpoints(opts)

	args := []any{
		opts.Project,
		opts.Query,
		opts.EntityTypes,
		opts.TagsAny,
		tokens,
		likePatterns,
		orTSQuery,
		includeCheckpoints,
		opts.IncludeHistorical,
		candidateK,
		opts.Limit,
	}

	var (
		found []searchRow
		err   error
	)
	withSemantic := len(queryVec) > 0 && hasNonZeroNorm(queryVec)
	var semVec []float32
	if withSemantic {
		semVec = queryVec
		args = append(args, vecLiteral(queryVec), opts.MinSimilarity)
	}
	found, err = r.runSearchCandidates(ctx, withSemantic, args)
	if err != nil {
		return nil, nil, err
	}
	return r.fetchResultsWithOptions(ctx, found, opts, semVec)
}

func scanSearchRows(rows pgx.Rows) ([]searchRow, error) {
	defer rows.Close()

	var found []searchRow
	for rows.Next() {
		var rr searchRow
		if err := rows.Scan(&rr.id, &rr.name, &rr.typ, &rr.project, &rr.avgConf, &rr.score); err != nil {
			return nil, err
		}
		found = append(found, rr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return found, nil
}

func (r *postgresMemory) runSearchCandidates(ctx context.Context, withSemantic bool, args []any) ([]searchRow, error) {
	var useIterativeScan bool
	if withSemantic {
		// Probe before starting the search tx so we never hold two pool connections at once.
		useIterativeScan = r.supportsIterativeScan(ctx)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Keep pg_trgm.similarity_threshold aligned with the explicit >= 0.35 check
	// so the `%` operator can push down to idx_entities_name_trgm_ops.
	if _, err := tx.Exec(ctx, `SET LOCAL pg_trgm.similarity_threshold = 0.35`); err != nil {
		return nil, fmt.Errorf("set pg_trgm.similarity_threshold: %w", err)
	}
	if withSemantic {
		if _, err := tx.Exec(ctx, `SET LOCAL hnsw.ef_search = 100`); err != nil {
			return nil, fmt.Errorf("set hnsw.ef_search: %w", err)
		}
		if useIterativeScan {
			if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = 'relaxed_order'`); err != nil {
				return nil, fmt.Errorf("set hnsw.iterative_scan: %w", err)
			}
		}
	}

	rows, err := tx.Query(ctx, buildSearchSQL(withSemantic), args...)
	if err != nil {
		return nil, err
	}
	return scanSearchRows(rows)
}

// searchRow holds per-entity scoring data from the search CTE.
type searchRow struct {
	id      int
	name    string
	typ     string
	project string
	avgConf float64
	score   float64
}

// fetchResults preserves the default batched hydration entry point for callers
// such as GetTopEntities that do not pass SearchOptions.
func (r *postgresMemory) fetchResults(ctx context.Context, found []searchRow) ([]entity.SearchResult, []int, error) {
	return r.fetchResultsWithOptions(ctx, found, entity.SearchOptions{}, nil)
}

// fetchResultsWithOptions batch-hydrates active observations, relations,
// optional superseded observations, and optional 1-hop neighbors.
func (r *postgresMemory) fetchResultsWithOptions(ctx context.Context, found []searchRow, opts entity.SearchOptions, queryVec []float32) ([]entity.SearchResult, []int, error) {
	if len(found) == 0 {
		return []entity.SearchResult{}, []int{}, nil
	}

	results := make([]entity.SearchResult, len(found))
	ids := make([]int, len(found))
	idxByID := make(map[int]int, len(found))
	for i, rr := range found {
		var confPtr *float64
		if rr.avgConf != 1.0 {
			c := rr.avgConf
			confPtr = &c
		}
		score := rr.score
		results[i] = entity.SearchResult{
			Name:       rr.name,
			Type:       rr.typ,
			Project:    rr.project,
			Confidence: confPtr,
			Score:      &score,
		}
		ids[i] = rr.id
		idxByID[rr.id] = i
	}

	if err := r.hydrateObservations(ctx, ids, idxByID, results, opts.Query, queryVec); err != nil {
		return nil, nil, err
	}
	if err := r.hydrateRelations(ctx, ids, idxByID, results); err != nil {
		return nil, nil, err
	}
	if opts.IncludeHistorical {
		if err := r.hydrateHistoricalObservations(ctx, ids, idxByID, results); err != nil {
			return nil, nil, err
		}
	}
	if opts.ExpandHops == 1 {
		if err := r.hydrateNeighbors(ctx, ids, idxByID, results, shouldIncludeCheckpoints(opts)); err != nil {
			return nil, nil, err
		}
	}

	return results, ids, nil
}

func (r *postgresMemory) hydrateObservations(ctx context.Context, ids []int, idxByID map[int]int, results []entity.SearchResult, query string, queryVec []float32) error {
	var (
		obsRows pgx.Rows
		err     error
	)
	if strings.TrimSpace(query) == "" {
		obsRows, err = r.pool.Query(ctx, `
			SELECT o.entity_id, o.content
			FROM memory_observations o
			WHERE o.entity_id = ANY($1::int[])
			  AND o.deleted_at IS NULL
			  AND o.valid_until IS NULL
			ORDER BY o.entity_id, o.created_at DESC, o.id DESC`, ids)
	} else {
		tokens := searchTokens(query)
		orTSQuery := buildOrTSQuery(query)
		simOrder := ""
		args := []any{ids, query, tokens, orTSQuery}
		if len(queryVec) > 0 && hasNonZeroNorm(queryVec) {
			simOrder = `CASE WHEN o.embedding IS NOT NULL AND (o.embedding <=> $5::vector) <> 'NaN'::float8 THEN 1 - (o.embedding <=> $5::vector) ELSE NULL END DESC NULLS LAST,`
			args = append(args, vecLiteral(queryVec))
		}
		obsSQL := `
			WITH q_forms AS NOT MATERIALIZED (
				SELECT websearch_to_tsquery('simple', $2) AS q_web,
				       plainto_tsquery('simple', regexp_replace($2, '\W+', ' ', 'g')) AS q_norm,
				       CASE WHEN $4 <> '' THEN to_tsquery('simple', $4) ELSE NULL::tsquery END AS q_or
			)
			SELECT o.entity_id, o.content
			FROM memory_observations o
			CROSS JOIN q_forms qf
			WHERE o.entity_id = ANY($1::int[])
			  AND o.deleted_at IS NULL
			  AND o.valid_until IS NULL
			ORDER BY o.entity_id,
			         CASE
			             WHEN o.content_tsv @@ qf.q_web
			               OR o.content_tsv @@ qf.q_norm
			               OR (
			                   COALESCE(array_length($3::text[], 1), 0) > 0
			                   AND NOT EXISTS (
			                       SELECT 1 FROM unnest($3::text[]) AS tok
			                       WHERE strpos(lower(o.content), tok) = 0
			                   )
			               ) THEN 2
			             WHEN qf.q_or IS NOT NULL AND o.content_tsv @@ qf.q_or THEN 1
			             ELSE 0
			         END DESC,
			         GREATEST(
			             CASE WHEN o.content_tsv @@ qf.q_web THEN ts_rank(o.content_tsv, qf.q_web) ELSE 0.0 END,
			             CASE WHEN o.content_tsv @@ qf.q_norm THEN ts_rank(o.content_tsv, qf.q_norm) ELSE 0.0 END,
			             CASE WHEN qf.q_or IS NOT NULL AND o.content_tsv @@ qf.q_or THEN 0.35 * ts_rank(o.content_tsv, qf.q_or) ELSE 0.0 END
			         ) DESC,
			         ` + simOrder + `
			         o.created_at DESC,
			         o.id DESC`
		obsRows, err = r.pool.Query(ctx, obsSQL, args...)
	}
	if err != nil {
		return err
	}
	defer obsRows.Close()

	for obsRows.Next() {
		var entityID int
		var content string
		if err := obsRows.Scan(&entityID, &content); err != nil {
			return err
		}
		if i, ok := idxByID[entityID]; ok {
			results[i].Observations = append(results[i].Observations, content)
		}
	}
	return obsRows.Err()
}

func (r *postgresMemory) hydrateRelations(ctx context.Context, ids []int, idxByID map[int]int, results []entity.SearchResult) error {
	relRows, err := r.pool.Query(ctx, `
		SELECT r.from_entity_id, r.to_entity_id, fe.name, r.relation_type, te.name
		FROM memory_relations r
		JOIN memory_entities fe ON fe.id = r.from_entity_id
		JOIN memory_entities te ON te.id = r.to_entity_id
		WHERE r.from_entity_id = ANY($1::int[]) OR r.to_entity_id = ANY($1::int[])
		ORDER BY r.id ASC`, ids)
	if err != nil {
		return err
	}
	defer relRows.Close()

	for relRows.Next() {
		var fromID, toID int
		var fromName, relType, toName string
		if err := relRows.Scan(&fromID, &toID, &fromName, &relType, &toName); err != nil {
			return err
		}
		formatted := fmt.Sprintf("%s --%s--> %s", fromName, relType, toName)
		if i, ok := idxByID[fromID]; ok {
			results[i].Relations = append(results[i].Relations, formatted)
		}
		if toID != fromID {
			if i, ok := idxByID[toID]; ok {
				results[i].Relations = append(results[i].Relations, formatted)
			}
		}
	}
	return relRows.Err()
}

func (r *postgresMemory) hydrateHistoricalObservations(ctx context.Context, ids []int, idxByID map[int]int, results []entity.SearchResult) error {
	histRows, err := r.pool.Query(ctx, `
		SELECT entity_id,
		       content,
		       to_char(valid_from AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
		       to_char(valid_until AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
		       superseded_by
		FROM memory_observations
		WHERE entity_id = ANY($1::int[])
		  AND valid_until IS NOT NULL
		  AND deleted_at IS NULL
		ORDER BY entity_id, valid_until DESC, id DESC`, ids)
	if err != nil {
		return err
	}
	defer histRows.Close()

	for histRows.Next() {
		var entityID int
		var h entity.HistoricalObservation
		if err := histRows.Scan(&entityID, &h.Content, &h.ValidFrom, &h.ValidUntil, &h.SupersededBy); err != nil {
			return err
		}
		if i, ok := idxByID[entityID]; ok {
			results[i].HistoricalObservations = append(results[i].HistoricalObservations, h)
		}
	}
	return histRows.Err()
}

func (r *postgresMemory) hydrateNeighbors(ctx context.Context, ids []int, idxByID map[int]int, results []entity.SearchResult, includeCheckpoints bool) error {
	neighborRows, err := r.pool.Query(ctx, `
		WITH edges AS (
			SELECT r.from_entity_id AS primary_id,
			       te.id AS neighbor_id,
			       te.name AS neighbor_name,
			       te.entity_type AS neighbor_type,
			       te.last_accessed_at,
			       te.updated_at,
			       fe.name || ' --' || r.relation_type || '--> ' || te.name AS rel_str,
			       r.id AS rel_id
			FROM memory_relations r
			JOIN memory_entities fe ON fe.id = r.from_entity_id
			JOIN memory_entities te ON te.id = r.to_entity_id
			WHERE r.from_entity_id = ANY($1::int[])
			  AND fe.project_id = te.project_id
			  AND NOT (te.id = ANY($1::int[]))
			  AND ($2::bool OR te.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
			UNION ALL
			SELECT r.to_entity_id AS primary_id,
			       fe.id AS neighbor_id,
			       fe.name AS neighbor_name,
			       fe.entity_type AS neighbor_type,
			       fe.last_accessed_at,
			       fe.updated_at,
			       fe.name || ' --' || r.relation_type || '--> ' || te.name AS rel_str,
			       r.id AS rel_id
			FROM memory_relations r
			JOIN memory_entities fe ON fe.id = r.from_entity_id
			JOIN memory_entities te ON te.id = r.to_entity_id
			WHERE r.to_entity_id = ANY($1::int[])
			  AND fe.project_id = te.project_id
			  AND NOT (fe.id = ANY($1::int[]))
			  AND ($2::bool OR fe.entity_type NOT IN ('checkpoint', 'checkpoint_trail'))
		),
		dedup_edges AS (
			SELECT *,
			       ROW_NUMBER() OVER (PARTITION BY primary_id, neighbor_id ORDER BY rel_id ASC) AS dup_rn
			FROM edges
		),
		ranked_neighbors AS (
			SELECT primary_id, neighbor_id, neighbor_name, neighbor_type, rel_str,
			       ROW_NUMBER() OVER (
			           PARTITION BY primary_id
			           ORDER BY last_accessed_at DESC NULLS LAST, updated_at DESC, neighbor_id DESC
			       ) AS rn
			FROM dedup_edges
			WHERE dup_rn = 1
		)
		SELECT rn.primary_id, rn.neighbor_name, rn.neighbor_type, rn.rel_str,
		       COALESCE(obs.observations, '{}'::text[])
		FROM ranked_neighbors rn
		LEFT JOIN LATERAL (
			SELECT array_agg(c ORDER BY created_at DESC, id DESC) AS observations
			FROM (
				SELECT o.content AS c, o.created_at, o.id
				FROM memory_observations o
				WHERE o.entity_id = rn.neighbor_id
				  AND o.deleted_at IS NULL
				  AND o.valid_until IS NULL
				ORDER BY o.created_at DESC, o.id DESC
				LIMIT $3::int
			) top_obs
		) obs ON true
		WHERE rn.rn <= $3::int
		ORDER BY rn.primary_id, rn.rn`, ids, includeCheckpoints, maxNeighborsPerEntity)
	if err != nil {
		return err
	}
	defer neighborRows.Close()

	for neighborRows.Next() {
		var primaryID int
		var rel entity.RelatedEntity
		var obs []string
		if err := neighborRows.Scan(&primaryID, &rel.Name, &rel.Type, &rel.Relation, &obs); err != nil {
			return err
		}
		if len(obs) > 0 {
			rel.Observations = obs
		}
		if i, ok := idxByID[primaryID]; ok {
			results[i].RelatedEntities = append(results[i].RelatedEntities, rel)
		}
	}
	return neighborRows.Err()
}
