// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"slices"
	"testing"
	"time"
)

func TestConfigRetrievalDefaultsAndBounds(t *testing.T) {
	t.Run("SemanticMinSimilarity", func(t *testing.T) {
		cases := []struct {
			raw  string
			want float64
		}{
			{"", 0.42},
			{"   ", 0.42},
			{"0.55", 0.55},
			{"1", 1.0},
			{"1.0", 1.0},
			{"0", 0.42},
			{"-0.5", 0.42},
			{"-3", 0.42},
			{"1.5", 0.42},
			{"abc", 0.42},
			{"NaN", 0.42},
			{"nan", 0.42},
			{"+Inf", 0.42},
			{"-Inf", 0.42},
		}
		for _, tc := range cases {
			if got := parseSemanticMinSimilarity(tc.raw); got != tc.want {
				t.Errorf("parseSemanticMinSimilarity(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("EmbedTimeout", func(t *testing.T) {
		cases := []struct {
			raw  string
			want time.Duration
		}{
			{"", 15 * time.Second},
			{"   ", 15 * time.Second},
			{"30", 30 * time.Second},
			{"1", 1 * time.Second},
			{"0", 15 * time.Second},
			{"-3", 15 * time.Second},
			{"1.5", 15 * time.Second},
			{"abc", 15 * time.Second},
		}
		for _, tc := range cases {
			if got := parseEmbedTimeout(tc.raw); got != tc.want {
				t.Errorf("parseEmbedTimeout(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("Load wires retrieval config", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/mem")
		t.Setenv("MEMORY_API_TOKEN", "test-token")
		t.Setenv("PUBLIC_URL", "https://memory.example.com")
		t.Setenv("SEMANTIC_MIN_SIMILARITY", "0.55")
		t.Setenv("EMBED_TIMEOUT_SECONDS", "30")

		cfg := Load()
		if cfg.SemanticMinSimilarity != 0.55 {
			t.Errorf("cfg.SemanticMinSimilarity = %v, want 0.55", cfg.SemanticMinSimilarity)
		}
		if cfg.EmbedTimeout != 30*time.Second {
			t.Errorf("cfg.EmbedTimeout = %v, want 30s", cfg.EmbedTimeout)
		}
	})

	t.Run("Load uses defaults when unset or invalid", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/mem")
		t.Setenv("MEMORY_API_TOKEN", "test-token")
		t.Setenv("PUBLIC_URL", "https://memory.example.com")
		t.Setenv("SEMANTIC_MIN_SIMILARITY", "0")
		t.Setenv("EMBED_TIMEOUT_SECONDS", "-3")

		cfg := Load()
		if cfg.SemanticMinSimilarity != 0.42 {
			t.Errorf("cfg.SemanticMinSimilarity = %v, want 0.42", cfg.SemanticMinSimilarity)
		}
		if cfg.EmbedTimeout != 15*time.Second {
			t.Errorf("cfg.EmbedTimeout = %v, want 15s", cfg.EmbedTimeout)
		}
	})

	t.Run("EntityTypes", func(t *testing.T) {
		types := EntityTypes()
		if !slices.Contains(types, "task") {
			t.Errorf("EntityTypes() = %v, want to contain 'task'", types)
		}
		if slices.Contains(types, "checkpoint") {
			t.Errorf("EntityTypes() = %v, must omit 'checkpoint'", types)
		}
		if slices.Contains(types, "checkpoint_trail") {
			t.Errorf("EntityTypes() = %v, must omit 'checkpoint_trail'", types)
		}
	})
}
