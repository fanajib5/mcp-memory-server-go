// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcp-memory-server/internal/entity"
)

func TestSearchHelpers(t *testing.T) {
	t.Run("searchTokens", func(t *testing.T) {
		cases := []struct {
			in   string
			want []string
		}{
			{"", nil},
			{"   \t\n ", nil},
			{"pg_hba.conf", []string{"pg_hba.conf"}},
			{"  Postgres   PG_HBA  100% ", []string{"postgres", "pg_hba", "100%"}},
		}
		for _, tc := range cases {
			got := searchTokens(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("searchTokens(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		}
	})

	t.Run("escapeLike", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"plain", "plain"},
			{"pg_hba", `pg\_hba`},
			{"100%", `100\%`},
			{`a\b`, `a\\b`},
			{`a\_b%c\`, `a\\\_b\%c\\`},
		}
		for _, tc := range cases {
			got := escapeLike(tc.in)
			if got != tc.want {
				t.Errorf("escapeLike(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("buildOrTSQuery", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"", ""},
			{"   ", ""},
			{"---", ""},
			{"!@#$%^&*()", ""},
			{"foo bar baz", "foo | bar | baz"},
			{"Foo foo BAR", "foo | bar"},
			{"embedded-postgres", "embedded | postgres"},
			{"pg_hba.conf", "pg | hba | conf"},
			{"Go 1.26! go", "go | 1 | 26"},
			{"Café-latte", "café | latte"},
		}
		for _, tc := range cases {
			got := buildOrTSQuery(tc.in)
			if got != tc.want {
				t.Errorf("buildOrTSQuery(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("shouldIncludeCheckpoints", func(t *testing.T) {
		cases := []struct {
			name string
			opts entity.SearchOptions
			want bool
		}{
			{"default", entity.SearchOptions{}, false},
			{"explicit flag", entity.SearchOptions{IncludeCheckpoints: true}, true},
			{"entity type checkpoint", entity.SearchOptions{EntityTypes: []string{"checkpoint"}}, true},
			{"entity type checkpoint_trail", entity.SearchOptions{EntityTypes: []string{"checkpoint_trail"}}, true},
			{"entity type task", entity.SearchOptions{EntityTypes: []string{"task"}}, false},
			{"mixed types with checkpoint", entity.SearchOptions{EntityTypes: []string{"task", "checkpoint"}}, true},
		}
		for _, tc := range cases {
			got := shouldIncludeCheckpoints(tc.opts)
			if got != tc.want {
				t.Errorf("%s: shouldIncludeCheckpoints(%+v) = %v, want %v", tc.name, tc.opts, got, tc.want)
			}
		}
	})
}

func TestSupportsIterativeScanLiveDB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	if err := EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	repo := NewMemoryRepository(pool).(*postgresMemory)
	if !repo.supportsIterativeScan(ctx) {
		t.Fatal("supportsIterativeScan() = false on pgvector test DB, want true")
	}
}
