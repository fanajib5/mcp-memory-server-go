// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package usecase

import (
	"context"
	"fmt"
	"log"
	"strings"

	"mcp-memory-server/internal/entity"
	"mcp-memory-server/internal/gateway"
)

const maxSyncReembedObservations = 50

func (u *MemoryUseCase) CreateEntities(ctx context.Context, project string, entities []entity.EntityInput) ([]string, error) {
	project = defaultProject(project)
	type embedSlot struct {
		entityIdx int
		obsIdx    int
	}
	var slots []embedSlot
	var texts []string
	for i := range entities {
		entities[i].Type = normalizeEntityType(entities[i].Type)
		entities[i].Confidences = clampConfidences(entities[i].Confidences)
		if u.embedder == nil || gateway.IsInternalCheckpointType(entities[i].Type) {
			continue
		}
		for j, obs := range entities[i].Observations {
			if NormalizeObservationContent(obs) == "" {
				continue
			}
			slots = append(slots, embedSlot{entityIdx: i, obsIdx: j})
			texts = append(texts, gateway.FormatObservationForEmbedding(entities[i].Type, entities[i].Name, obs))
		}
	}
	if len(texts) > 0 {
		vecs := u.embedTexts(ctx, texts)
		if len(vecs) == len(slots) {
			for k, slot := range slots {
				if entities[slot.entityIdx].Embeddings == nil {
					entities[slot.entityIdx].Embeddings = make([][]float32, len(entities[slot.entityIdx].Observations))
				}
				entities[slot.entityIdx].Embeddings[slot.obsIdx] = vecs[k]
			}
		}
	}
	created, err := u.repo.CreateEntities(ctx, project, entities)
	if err != nil {
		return nil, err
	}
	for _, name := range created {
		u.publish(project, name, "entity_created")
	}
	return created, nil
}

func (u *MemoryUseCase) AddObservations(ctx context.Context, project, entityName string, observations []string, confidences []float64, attr ...entity.Attribution) error {
	project = defaultProject(project)
	var embeddings [][]float32
	if u.embedder != nil && len(observations) > 0 {
		entityType, err := u.repo.GetEntityType(ctx, project, entityName)
		if err != nil {
			return err
		}
		if entityType == "" {
			entityType = "concept"
		}
		if !gateway.IsInternalCheckpointType(entityType) {
			var idxs []int
			var texts []string
			for i, obs := range observations {
				if NormalizeObservationContent(obs) == "" {
					continue
				}
				idxs = append(idxs, i)
				texts = append(texts, gateway.FormatObservationForEmbedding(entityType, entityName, obs))
			}
			if len(texts) > 0 {
				vecs := u.embedTexts(ctx, texts)
				if len(vecs) == len(idxs) {
					embeddings = make([][]float32, len(observations))
					for k, idx := range idxs {
						embeddings[idx] = vecs[k]
					}
				}
			}
		}
	}
	if err := u.repo.AddObservations(ctx, project, entityName, observations, clampConfidences(confidences), embeddings, attr...); err != nil {
		return err
	}
	u.publish(project, entityName, "observation_added")
	return nil
}

func (u *MemoryUseCase) CreateRelations(ctx context.Context, project string, relations []entity.RelationInput) ([]string, error) {
	project = defaultProject(project)
	for i := range relations {
		relations[i].RelationType = normalizeRelationType(relations[i].RelationType)
		if relations[i].RelationType == "" {
			return nil, fmt.Errorf("relation has empty type after normalization")
		}
	}
	created, err := u.repo.CreateRelations(ctx, project, relations)
	if err != nil {
		return nil, err
	}
	for _, r := range relations {
		u.publish(project, r.From, "relation_created")
	}
	return created, nil
}

func (u *MemoryUseCase) DeleteEntities(ctx context.Context, project string, names []string) error {
	project = defaultProject(project)
	if err := u.repo.DeleteEntities(ctx, project, names); err != nil {
		return err
	}
	for _, name := range names {
		u.publish(project, name, "entity_deleted")
	}
	return nil
}

func (u *MemoryUseCase) UpdateEntity(ctx context.Context, project, oldName, newName, entityType string) error {
	project = defaultProject(project)
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return fmt.Errorf("entity name is required")
	}
	et := normalizeEntityType(entityType)
	var oldType string
	if u.embedder != nil {
		var err error
		oldType, err = u.repo.GetEntityType(ctx, project, oldName)
		if err != nil {
			return err
		}
	}
	if err := u.repo.UpdateEntity(ctx, project, oldName, newName, et); err != nil {
		return err
	}
	if u.embedder != nil && (newName != oldName || et != oldType) && !gateway.IsInternalCheckpointType(et) {
		active, err := u.repo.ListActiveObservationsByEntity(ctx, project, newName)
		if err != nil {
			log.Printf("re-embed skipped for %q (list active observations failed): %v", newName, err)
		} else if len(active) > 0 && len(active) <= maxSyncReembedObservations {
			texts := make([]string, len(active))
			for i, obs := range active {
				texts[i] = gateway.FormatObservationForEmbedding(et, newName, obs.Content)
			}
			vecs := u.embedTexts(ctx, texts)
			if len(vecs) == len(active) {
				for i, obs := range active {
					if len(vecs[i]) == 0 {
						continue
					}
					if err := u.repo.UpdateObservationEmbedding(ctx, obs.ID, vecs[i], gateway.CurrentEmbeddingVersion); err != nil {
						log.Printf("re-embed update failed for observation %d on %q: %v", obs.ID, newName, err)
					}
				}
			}
		}
	}
	if newName != oldName {
		u.publish(project, newName, "entity_renamed")
	} else {
		u.publish(project, newName, "entity_type_changed")
	}
	return nil
}

func (u *MemoryUseCase) DeleteObservation(ctx context.Context, project string, id int) error {
	project = defaultProject(project)
	if err := u.repo.DeleteObservation(ctx, project, id); err != nil {
		return err
	}
	u.publish(project, "", "observation_deleted")
	return nil
}

func (u *MemoryUseCase) UpdateObservation(ctx context.Context, project string, id int, content string, newConfidence *float64) error {
	project = defaultProject(project)
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("observation content is required")
	}
	var conf *float64
	if newConfidence != nil {
		c := clampConfidence(*newConfidence)
		conf = &c
	}
	var vec []float32
	if u.embedder != nil {
		entityName, entityType, err := u.repo.GetObservationEntityMeta(ctx, project, id)
		if err != nil {
			return err
		}
		if !gateway.IsInternalCheckpointType(entityType) {
			emb := u.embedTexts(ctx, []string{gateway.FormatObservationForEmbedding(entityType, entityName, content)})
			if len(emb) > 0 {
				vec = emb[0]
			}
		}
	}
	if err := u.repo.UpdateObservation(ctx, project, id, content, conf, vec); err != nil {
		return err
	}
	u.publish(project, "", "observation_updated")
	return nil
}

func (u *MemoryUseCase) DeleteRelation(ctx context.Context, project string, id int) error {
	project = defaultProject(project)
	if err := u.repo.DeleteRelation(ctx, project, id); err != nil {
		return err
	}
	u.publish(project, "", "relation_deleted")
	return nil
}

func (u *MemoryUseCase) DeleteObservationByContent(ctx context.Context, project, entityName, content string) error {
	project = defaultProject(project)
	if err := u.repo.DeleteObservationByContent(ctx, project, entityName, content); err != nil {
		return err
	}
	u.publish(project, entityName, "observation_deleted")
	return nil
}

func (u *MemoryUseCase) UpdateObservationByContent(ctx context.Context, project, entityName, oldContent, newContent string, newConfidence *float64) error {
	project = defaultProject(project)
	if strings.TrimSpace(newContent) == "" {
		return fmt.Errorf("new content is required")
	}
	var conf *float64
	if newConfidence != nil {
		c := clampConfidence(*newConfidence)
		conf = &c
	}
	var vec []float32
	if u.embedder != nil {
		entityType, err := u.repo.GetEntityType(ctx, project, entityName)
		if err != nil {
			return err
		}
		if entityType != "" && !gateway.IsInternalCheckpointType(entityType) {
			emb := u.embedTexts(ctx, []string{gateway.FormatObservationForEmbedding(entityType, entityName, newContent)})
			if len(emb) > 0 {
				vec = emb[0]
			}
		}
	}
	if err := u.repo.UpdateObservationByContent(ctx, project, entityName, oldContent, newContent, conf, vec); err != nil {
		return err
	}
	u.publish(project, entityName, "observation_updated")
	return nil
}

func (u *MemoryUseCase) SupersedeObservation(ctx context.Context, project, entityName, oldContent, newContent string, newConfidence *float64, attr ...entity.Attribution) (oldID, newID int, err error) {
	project = defaultProject(project)
	if strings.TrimSpace(newContent) == "" {
		return 0, 0, fmt.Errorf("new content is required")
	}
	var conf *float64
	if newConfidence != nil {
		c := clampConfidence(*newConfidence)
		conf = &c
	}
	var a entity.Attribution
	if len(attr) > 0 {
		a = attr[0]
	}
	var vec []float32
	embVersion := int16(1)
	if u.embedder != nil {
		entityType, err := u.repo.GetEntityType(ctx, project, entityName)
		if err != nil {
			return 0, 0, err
		}
		if entityType != "" && !gateway.IsInternalCheckpointType(entityType) {
			emb := u.embedTexts(ctx, []string{gateway.FormatObservationForEmbedding(entityType, entityName, newContent)})
			if len(emb) > 0 && len(emb[0]) > 0 {
				vec = emb[0]
				embVersion = gateway.CurrentEmbeddingVersion
			}
		}
	}
	oldID, newID, err = u.repo.SupersedeObservation(ctx, project, entityName, oldContent, newContent, conf, vec, embVersion, a)
	if err != nil {
		return 0, 0, err
	}
	u.publish(project, entityName, "observation_superseded")
	return oldID, newID, nil
}

func (u *MemoryUseCase) DeleteRelationByTriple(ctx context.Context, project, from, to, relationType string) error {
	project = defaultProject(project)
	relType := normalizeRelationType(relationType)
	if relType == "" {
		return fmt.Errorf("relation type is required")
	}
	if err := u.repo.DeleteRelationByTriple(ctx, project, from, to, relType); err != nil {
		return err
	}
	u.publish(project, from, "relation_deleted")
	return nil
}
