// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"mcp-memory-server/internal/entity"
)

// GetTopEntities returns top non-checkpoint entities in the project ordered by bounded recency and confidence.
func (r *postgresMemory) GetTopEntities(ctx context.Context, project string, limit int) ([]entity.SearchResult, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, name, entity_type, project_id, avg_conf, (avg_conf * recency_factor) AS final_score
		FROM (
		  SELECT e.id, e.name, e.entity_type, e.project_id,
		         COALESCE(avg(COALESCE(o.confidence, 1.0)), 1.0) AS avg_conf,
		         (0.75 + 0.25 * exp(-GREATEST(0.0, extract(epoch FROM (now() - coalesce(e.last_accessed_at, e.created_at)))) / (90 * 86400.0))) AS recency_factor
		  FROM memory_entities e
		  LEFT JOIN memory_observations o ON o.entity_id = e.id AND o.deleted_at IS NULL AND o.valid_until IS NULL
		  WHERE e.project_id = $1
		    AND e.entity_type NOT IN ('checkpoint', 'checkpoint_trail')
		  GROUP BY e.id, e.name, e.entity_type, e.project_id, e.last_accessed_at, e.created_at
		) agg
		ORDER BY (avg_conf * recency_factor) DESC, id DESC
		LIMIT $2`, project, limit)
	if err != nil {
		return nil, err
	}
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

	results, _, err := r.fetchResults(ctx, found)
	return results, err
}

type graphEntityRow struct {
	id   int
	name string
	typ  string
}

func scanGraphEntityRows(rows pgx.Rows) ([]graphEntityRow, error) {
	defer rows.Close()

	var entities []graphEntityRow
	for rows.Next() {
		var er graphEntityRow
		if err := rows.Scan(&er.id, &er.name, &er.typ); err != nil {
			return nil, err
		}
		entities = append(entities, er)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entities, nil
}

func (r *postgresMemory) hydrateEntityObservations(ctx context.Context, entities []graphEntityRow) ([]entity.Entity, error) {
	if len(entities) == 0 {
		return []entity.Entity{}, nil
	}

	out := make([]entity.Entity, len(entities))
	ids := make([]int, len(entities))
	idxByID := make(map[int]int, len(entities))
	for i, e := range entities {
		out[i] = entity.Entity{
			Name:       e.name,
			EntityType: e.typ,
		}
		ids[i] = e.id
		idxByID[e.id] = i
	}

	obsRows, err := r.pool.Query(ctx, `
		SELECT entity_id, content
		FROM memory_observations
		WHERE entity_id = ANY($1::int[])
		  AND deleted_at IS NULL
		  AND valid_until IS NULL
		ORDER BY entity_id, created_at ASC, id ASC`, ids)
	if err != nil {
		return nil, err
	}
	defer obsRows.Close()

	for obsRows.Next() {
		var entityID int
		var content string
		if err := obsRows.Scan(&entityID, &content); err != nil {
			return nil, err
		}
		if idx, ok := idxByID[entityID]; ok {
			out[idx].Observations = append(out[idx].Observations, content)
		}
	}
	if err := obsRows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// GetRecentEntitiesByType returns entities of a given entity_type updated since a cutoff time.
func (r *postgresMemory) GetRecentEntitiesByType(ctx context.Context, project, entityType string, since time.Time) ([]entity.Entity, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT e.id, e.name, e.entity_type
		FROM memory_entities e
		WHERE e.project_id = $1 AND e.entity_type = $2 AND e.updated_at >= $3
		ORDER BY e.updated_at DESC, e.id DESC`, project, entityType, since)
	if err != nil {
		return nil, err
	}
	entities, err := scanGraphEntityRows(rows)
	if err != nil {
		return nil, err
	}
	return r.hydrateEntityObservations(ctx, entities)
}

// GetEntitiesByNames returns matching entities in the project with their active observations.
func (r *postgresMemory) GetEntitiesByNames(ctx context.Context, project string, names []string) ([]entity.Entity, error) {
	if len(names) == 0 {
		return []entity.Entity{}, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT e.id, e.name, e.entity_type
		FROM memory_entities e
		WHERE e.project_id = $1 AND e.name = ANY($2::text[])
		ORDER BY e.id ASC`, project, names)
	if err != nil {
		return nil, err
	}
	entities, err := scanGraphEntityRows(rows)
	if err != nil {
		return nil, err
	}
	return r.hydrateEntityObservations(ctx, entities)
}

// GetOpenTasks returns task entities in the project that do not have an active "status: done" observation.
func (r *postgresMemory) GetOpenTasks(ctx context.Context, project string) ([]entity.Entity, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT e.id, e.name, e.entity_type
		FROM memory_entities e
		WHERE e.project_id = $1
		  AND e.entity_type = 'task'
		  AND NOT EXISTS (
		      SELECT 1 FROM memory_observations o
		      WHERE o.entity_id = e.id
		        AND o.deleted_at IS NULL
		        AND o.valid_until IS NULL
		        AND o.content ILIKE '%status: done%'
		  )
		ORDER BY e.updated_at DESC, e.id DESC`, project)
	if err != nil {
		return nil, err
	}
	entities, err := scanGraphEntityRows(rows)
	if err != nil {
		return nil, err
	}
	return r.hydrateEntityObservations(ctx, entities)
}

// ReadGraph returns the graph for one project, or all projects when project == "".
func (r *postgresMemory) ReadGraph(ctx context.Context, project string) (*entity.FullGraph, error) {
	entQuery := `SELECT id, name, entity_type FROM memory_entities ORDER BY name`
	var entArgs []any
	if project != "" {
		entQuery = `SELECT id, name, entity_type FROM memory_entities WHERE project_id = $1 ORDER BY name`
		entArgs = []any{project}
	}
	entRows, err := r.pool.Query(ctx, entQuery, entArgs...)
	if err != nil {
		return nil, err
	}
	defer entRows.Close()

	type entRow struct {
		id   int
		name string
		typ  string
	}
	var entities []entRow
	for entRows.Next() {
		var e entRow
		if err := entRows.Scan(&e.id, &e.name, &e.typ); err != nil {
			return nil, err
		}
		entities = append(entities, e)
	}
	if err := entRows.Err(); err != nil {
		return nil, err
	}

	obsQuery := `SELECT o.entity_id, o.content FROM memory_observations o JOIN memory_entities e ON e.id = o.entity_id WHERE o.deleted_at IS NULL AND o.valid_until IS NULL`
	var obsArgs []any
	if project != "" {
		obsQuery += ` AND e.project_id = $1`
		obsArgs = []any{project}
	}
	obsRows, err := r.pool.Query(ctx, obsQuery, obsArgs...)
	if err != nil {
		return nil, err
	}
	defer obsRows.Close()
	obsByEntity := map[int][]string{}
	for obsRows.Next() {
		var entityID int
		var content string
		if err := obsRows.Scan(&entityID, &content); err != nil {
			return nil, err
		}
		obsByEntity[entityID] = append(obsByEntity[entityID], content)
	}
	if err := obsRows.Err(); err != nil {
		return nil, err
	}

	relQuery := `SELECT fe.name, r.relation_type, te.name
		FROM memory_relations r
		JOIN memory_entities fe ON fe.id = r.from_entity_id
		JOIN memory_entities te ON te.id = r.to_entity_id`
	var relArgs []any
	if project != "" {
		relQuery += ` WHERE fe.project_id = $1 AND te.project_id = $1`
		relArgs = []any{project}
	}
	relRows, err := r.pool.Query(ctx, relQuery, relArgs...)
	if err != nil {
		return nil, err
	}
	defer relRows.Close()
	var relations []string
	for relRows.Next() {
		var from, relType, to string
		if err := relRows.Scan(&from, &relType, &to); err != nil {
			return nil, err
		}
		relations = append(relations, fmt.Sprintf("%s --%s--> %s", from, relType, to))
	}
	if err := relRows.Err(); err != nil {
		return nil, err
	}

	graph := &entity.FullGraph{Relations: relations}
	for _, e := range entities {
		graph.Entities = append(graph.Entities, entity.Entity{
			Name: e.name, EntityType: e.typ, Observations: obsByEntity[e.id],
		})
	}
	return graph, nil
}
