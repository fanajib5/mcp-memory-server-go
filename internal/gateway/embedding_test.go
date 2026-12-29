// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOllamaClientEmbed(t *testing.T) {
	// Fake Ollama server returning a fixed 2-dim embedding per text.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"test","embeddings":[[0.1,0.2],[0.3,0.4]]}`))
	}))
	defer srv.Close()

	c := NewOllamaClient(srv.URL, "test-model")
	vecs, err := c.Embed(context.Background(), []string{"hello", "world"})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	if len(vecs) != 2 {
		t.Fatalf("got %d vectors, want 2", len(vecs))
	}
	if len(vecs[0]) != 2 || vecs[0][0] != 0.1 {
		t.Fatalf("vec[0] = %v, want [0.1, 0.2]", vecs[0])
	}
}

func TestOllamaClientEmptyInput(t *testing.T) {
	c := NewOllamaClient("http://unused", "test")
	vecs, err := c.Embed(context.Background(), nil)
	if err != nil {
		t.Fatalf("embed empty: %v", err)
	}
	if vecs != nil {
		t.Fatalf("expected nil for empty input, got %v", vecs)
	}
}

func TestOllamaClientServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"model not found"}`))
	}))
	defer srv.Close()

	c := NewOllamaClient(srv.URL, "bad-model")
	_, err := c.Embed(context.Background(), []string{"hi"})
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
}

func TestNoopEmbedder(t *testing.T) {
	n := NoopEmbedder()
	vecs, err := n.Embed(context.Background(), []string{"anything"})
	if err != nil {
		t.Fatalf("noop embed: %v", err)
	}
	if vecs != nil {
		t.Fatalf("noop should return nil, got %v", vecs)
	}
}

func TestFormatObservationForEmbedding(t *testing.T) {
	if CurrentEmbeddingVersion != 2 {
		t.Fatalf("CurrentEmbeddingVersion = %d, want 2", CurrentEmbeddingVersion)
	}

	cases := []struct {
		entityType string
		entityName string
		content    string
		want       string
	}{
		{"project", "MIS-APAR", "port 5433", "[project] MIS-APAR: port 5433"},
		{"", "MIS-APAR", "port 5433", "[concept] MIS-APAR: port 5433"},
		{"   ", "  MIS-APAR  ", "  port 5433 \n", "[concept] MIS-APAR: port 5433"},
		{"  tool ", "  pgvector  ", "  HNSW index  ", "[tool] pgvector: HNSW index"},
	}
	for _, tc := range cases {
		if got := FormatObservationForEmbedding(tc.entityType, tc.entityName, tc.content); got != tc.want {
			t.Errorf("FormatObservationForEmbedding(%q, %q, %q) = %q, want %q",
				tc.entityType, tc.entityName, tc.content, got, tc.want)
		}
	}
}

func TestIsInternalCheckpointType(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"checkpoint", true},
		{"checkpoint_trail", true},
		{" CHECKPOINT ", true},
		{" Checkpoint_Trail ", true},
		{"task", false},
		{"project", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsInternalCheckpointType(tc.in); got != tc.want {
			t.Errorf("IsInternalCheckpointType(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
