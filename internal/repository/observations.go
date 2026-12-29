// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"

	"mcp-memory-server/internal/entity"
)

func (r *postgresMemory) DeleteObservation(ctx context.Context, project string, id int) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Read old content + entity name before soft-delete (for history).
	var entityID int
	var entityName, oldContent string
	err = tx.QueryRow(ctx, `
		SELECT o.entity_id, e.name, o.content FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND o.id = $2 AND o.deleted_at IS NULL`, project, id,
	).Scan(&entityID, &entityName, &oldContent)
	if err != nil {
		return fmt.Errorf("observation not found in project %q: %w", project, err)
	}

	tag, err := tx.Exec(ctx,
		`UPDATE memory_observations
		 SET deleted_at = now(), valid_until = COALESCE(valid_until, now())
		 WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("observation not found in project %q", project)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO memory_history (project_id, entity_id, entity_name, observation_id, action, old_value) VALUES ($1, $2, $3, $4, 'observation_deleted', $5)`,
		project, entityID, entityName, id, oldContent,
	); err != nil {
		return fmt.Errorf("record observation_deleted history for %q: %w", entityName, err)
	}

	return tx.Commit(ctx)
}

func (r *postgresMemory) UpdateObservation(ctx context.Context, project string, id int, content string, newConfidence *float64, newEmbedding []float32) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Read old content + entity for history.
	var entityID int
	var entityName, oldContent string
	err = tx.QueryRow(ctx, `
		SELECT o.entity_id, e.name, o.content FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND o.id = $2 AND o.deleted_at IS NULL AND o.valid_until IS NULL`, project, id,
	).Scan(&entityID, &entityName, &oldContent)
	if err != nil {
		return fmt.Errorf("observation not found in project %q: %w", project, err)
	}

	setClauses := "content = $3"
	var args []any
	args = append(args, id, project, content)
	if newConfidence != nil {
		confExpr := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, *newConfidence)
		setClauses += ", confidence = " + confExpr
	}
	if len(newEmbedding) > 0 {
		embExpr := fmt.Sprintf("$%d::vector", len(args)+1)
		args = append(args, vecLiteral(newEmbedding))
		verExpr := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, currentEmbeddingVersion)
		setClauses += ", embedding = " + embExpr + ", embedding_version = " + verExpr
	} else if oldContent != content {
		// Keep existing vector for search continuity, but mark it stale for backfill.
		verExpr := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, defaultEmbeddingVersion)
		setClauses += ", embedding_version = " + verExpr
	}

	tag, err := tx.Exec(ctx, fmt.Sprintf(`
		UPDATE memory_observations SET %s
		FROM memory_entities e
		WHERE memory_observations.entity_id = e.id AND e.project_id = $2 AND memory_observations.id = $1
		  AND memory_observations.deleted_at IS NULL AND memory_observations.valid_until IS NULL`, setClauses), args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("observation not found in project %q", project)
	}

	// History: capture content change.
	if oldContent != content {
		if _, err := tx.Exec(ctx,
			`INSERT INTO memory_history (project_id, entity_id, entity_name, observation_id, action, old_value, new_value) VALUES ($1, $2, $3, $4, 'observation_updated', $5, $6)`,
			project, entityID, entityName, id, oldContent, content,
		); err != nil {
			return fmt.Errorf("record observation_updated history for %q: %w", entityName, err)
		}
	}

	return tx.Commit(ctx)
}

// UpdateObservationEmbedding updates only embedding and embedding_version without
// touching content, valid_from, or memory_history (used by backfill and re-embed).
func (r *postgresMemory) UpdateObservationEmbedding(ctx context.Context, id int, embedding []float32, version int16) error {
	var emb any
	if len(embedding) > 0 {
		emb = vecLiteral(embedding)
	}
	tag, err := r.pool.Exec(ctx,
		`UPDATE memory_observations SET embedding = $2::vector, embedding_version = $3 WHERE id = $1`,
		id, emb, version,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("observation %d not found", id)
	}
	return nil
}

// SupersedeObservation atomically replaces the newest active observation matching
// oldContent with a new active observation, linking the old row via valid_until
// and superseded_by. Copies old confidence when newConfidence is nil.
func (r *postgresMemory) SupersedeObservation(ctx context.Context, project, entityName, oldContent, newContent string, newConfidence *float64, newEmbedding []float32, embVersion int16, attr entity.Attribution) (oldID, newID int, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var entityID int
	var oldConf *float64
	err = tx.QueryRow(ctx, `
		SELECT o.id, o.entity_id, o.confidence
		FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND e.name = $2 AND o.content = $3
		  AND o.deleted_at IS NULL AND o.valid_until IS NULL
		ORDER BY o.created_at DESC, o.id DESC
		LIMIT 1
		FOR UPDATE OF o`,
		project, entityName, oldContent,
	).Scan(&oldID, &entityID, &oldConf)
	if err != nil {
		return 0, 0, fmt.Errorf("active observation %q not found on entity %q in project %q", oldContent, entityName, project)
	}

	var conf any
	var confVal *float64
	if newConfidence != nil {
		c := *newConfidence
		conf = c
		confVal = &c
	} else if oldConf != nil {
		c := *oldConf
		conf = c
		confVal = &c
	}

	var emb any
	ver := defaultEmbeddingVersion
	if len(newEmbedding) > 0 {
		emb = vecLiteral(newEmbedding)
		if embVersion > 0 {
			ver = embVersion
		} else {
			ver = currentEmbeddingVersion
		}
	}

	if err := tx.QueryRow(ctx, `
		INSERT INTO memory_observations (entity_id, content, confidence, embedding, embedding_version, source, session_id, agent_label, valid_from)
		VALUES ($1, $2, $3, $4::vector, $5, $6, $7, $8, now())
		RETURNING id`,
		entityID, newContent, conf, emb, ver, attr.Source, attr.SessionID, attr.AgentLabel,
	).Scan(&newID); err != nil {
		return 0, 0, fmt.Errorf("insert superseding observation for %q: %w", entityName, err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE memory_observations
		SET valid_until = now(), superseded_by = $2
		WHERE id = $1 AND deleted_at IS NULL AND valid_until IS NULL`,
		oldID, newID,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("mark old observation %d superseded: %w", oldID, err)
	}
	if tag.RowsAffected() != 1 {
		return 0, 0, fmt.Errorf("active observation %q not found on entity %q in project %q", oldContent, entityName, project)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO memory_history (project_id, entity_id, entity_name, observation_id, action, old_value, new_value, confidence, source, session_id, agent_label)
		VALUES ($1, $2, $3, $4, 'observation_superseded', $5, $6, $7, $8, $9, $10)`,
		project, entityID, entityName, newID, oldContent, newContent, confVal, attr.Source, attr.SessionID, attr.AgentLabel,
	); err != nil {
		return 0, 0, fmt.Errorf("record observation_superseded history for %q: %w", entityName, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return oldID, newID, nil
}

func (r *postgresMemory) DeleteObservationByContent(ctx context.Context, project, entityName, content string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var entityID, obsID int
	err = tx.QueryRow(ctx, `
		SELECT o.entity_id, o.id FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND e.name = $2 AND o.content = $3
		  AND o.deleted_at IS NULL AND o.valid_until IS NULL
		ORDER BY o.created_at DESC, o.id DESC
		LIMIT 1`,
		project, entityName, content).Scan(&entityID, &obsID)
	if err != nil {
		return fmt.Errorf("observation %q not found on entity %q in project %q", content, entityName, project)
	}

	tag, err := tx.Exec(ctx,
		`UPDATE memory_observations
		 SET deleted_at = now(), valid_until = COALESCE(valid_until, now())
		 WHERE id = $1 AND deleted_at IS NULL`, obsID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("observation %q not found on entity %q in project %q", content, entityName, project)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO memory_history (project_id, entity_id, entity_name, observation_id, action, old_value) VALUES ($1, $2, $3, $4, 'observation_deleted', $5)`,
		project, entityID, entityName, obsID, content,
	); err != nil {
		return fmt.Errorf("record observation_deleted history for %q: %w", entityName, err)
	}

	return tx.Commit(ctx)
}

func (r *postgresMemory) UpdateObservationByContent(ctx context.Context, project, entityName, oldContent, newContent string, newConfidence *float64, newEmbedding []float32) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var entityID, obsID int
	err = tx.QueryRow(ctx, `
		SELECT o.entity_id, o.id FROM memory_observations o
		JOIN memory_entities e ON e.id = o.entity_id
		WHERE e.project_id = $1 AND e.name = $2 AND o.content = $3
		  AND o.deleted_at IS NULL AND o.valid_until IS NULL
		ORDER BY o.created_at DESC, o.id DESC
		LIMIT 1`,
		project, entityName, oldContent).Scan(&entityID, &obsID)
	if err != nil {
		return fmt.Errorf("observation %q not found on entity %q in project %q", oldContent, entityName, project)
	}

	setClauses := "content = $3"
	var args []any
	args = append(args, obsID, project, newContent)
	if newConfidence != nil {
		confExpr := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, *newConfidence)
		setClauses += ", confidence = " + confExpr
	}
	if len(newEmbedding) > 0 {
		embExpr := fmt.Sprintf("$%d::vector", len(args)+1)
		args = append(args, vecLiteral(newEmbedding))
		verExpr := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, currentEmbeddingVersion)
		setClauses += ", embedding = " + embExpr + ", embedding_version = " + verExpr
	} else if oldContent != newContent {
		// Keep existing vector for search continuity, but mark it stale for backfill.
		verExpr := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, defaultEmbeddingVersion)
		setClauses += ", embedding_version = " + verExpr
	}

	tag, err := tx.Exec(ctx, fmt.Sprintf(`
		UPDATE memory_observations SET %s
		FROM memory_entities e
		WHERE memory_observations.entity_id = e.id AND e.project_id = $2 AND memory_observations.id = $1
		  AND memory_observations.deleted_at IS NULL AND memory_observations.valid_until IS NULL`, setClauses), args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("observation %q not found on entity %q in project %q", oldContent, entityName, project)
	}

	if oldContent != newContent {
		if _, err := tx.Exec(ctx,
			`INSERT INTO memory_history (project_id, entity_id, entity_name, observation_id, action, old_value, new_value) VALUES ($1, $2, $3, $4, 'observation_updated', $5, $6)`,
			project, entityID, entityName, obsID, oldContent, newContent,
		); err != nil {
			return fmt.Errorf("record observation_updated history for %q: %w", entityName, err)
		}
	}

	return tx.Commit(ctx)
}
