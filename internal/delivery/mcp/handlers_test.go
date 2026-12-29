package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	mcpgo "github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-memory-server/internal/entity"
	"mcp-memory-server/internal/repository"
	"mcp-memory-server/internal/usecase"
)

func newTestHandlers(t *testing.T) (*Handlers, *pgxpool.Pool) {
	t.Helper()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := repository.EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM memory_entities`); err != nil {
		t.Fatalf("clean entities: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM memory_history`); err != nil {
		t.Fatalf("clean history: %v", err)
	}

	repo := repository.NewMemoryRepository(pool)
	uc := usecase.NewMemoryUseCase(repo, nil, nil)
	return NewHandlers(uc), pool
}

func TestNewMCPToolsHandlers(t *testing.T) {
	h, pool := newTestHandlers(t)
	defer pool.Close()
	ctx := context.Background()
	project := "mcptestproj"

	// 1. Test handleCreateEntities with attribution and tags
	src := "claude-code"
	sess := "session-123"
	agent := "Claude Code @ kantor"
	cRes, _, err := h.handleCreateEntities(ctx, nil, CreateEntitiesInput{
		Project: project,
		Entities: []entity.EntityInput{
			{
				Name:         "TaskOne",
				Type:         "task",
				Observations: []string{"initial observation"},
				Tags:         []string{"backend", "critical"},
			},
		},
		Source:     &src,
		SessionID:  &sess,
		AgentLabel: &agent,
	})
	if err != nil {
		t.Fatalf("handleCreateEntities failed: %v", err)
	}
	if len(cRes.Content) == 0 {
		t.Fatalf("expected content in cRes")
	}

	// 2. Test handleAddObservations with attribution
	aRes, _, err := h.handleAddObservations(ctx, nil, AddObservationsInput{
		Project:      project,
		EntityName:   "TaskOne",
		Observations: []string{"status: working"},
		Source:       &src,
		SessionID:    &sess,
		AgentLabel:   &agent,
	})
	if err != nil {
		t.Fatalf("handleAddObservations failed: %v", err)
	}
	if len(aRes.Content) == 0 {
		t.Fatalf("expected content in aRes")
	}

	// 3. Test handleSearch with EntityTypes and TagsAny
	sRes, _, err := h.handleSearch(ctx, nil, SearchInput{
		Project:     project,
		Query:       "TaskOne",
		EntityTypes: []string{"task"},
		TagsAny:     []string{"backend"},
	})
	if err != nil {
		t.Fatalf("handleSearch failed: %v", err)
	}
	if len(sRes.Content) == 0 {
		t.Fatalf("expected content in sRes")
	}

	// 4. Test handleSaveCheckpoint
	saveRes, _, err := h.handleSaveCheckpoint(ctx, nil, SaveCheckpointInput{
		Project:     project,
		Focus:       "Implementing MCP tools",
		Uncommitted: "inputs.go, handlers.go",
		Blockers:    "none",
		NextStep:    "run tests",
		Breadcrumb:  "Working on MCP delivery layer",
		Source:      &src,
		SessionID:   &sess,
		AgentLabel:  &agent,
	})
	if err != nil {
		t.Fatalf("handleSaveCheckpoint failed: %v", err)
	}
	if len(saveRes.Content) == 0 {
		t.Fatalf("expected content in saveRes")
	}

	// 5. Test handleSessionBootstrap
	bootRes, _, err := h.handleSessionBootstrap(ctx, nil, SessionBootstrapInput{
		Project:    project,
		Source:     &src,
		SessionID:  &sess,
		AgentLabel: &agent,
	})
	if err != nil {
		t.Fatalf("handleSessionBootstrap failed: %v", err)
	}
	if len(bootRes.Content) == 0 {
		t.Fatalf("expected content in bootRes")
	}

	// 6. Test handleTimeline
	timeRes, _, err := h.handleTimeline(ctx, nil, TimelineInput{
		Project: project,
		Since:   time.Now().Add(-1 * time.Hour).Format(time.RFC3339),
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("handleTimeline failed: %v", err)
	}
	if len(timeRes.Content) == 0 {
		t.Fatalf("expected content in timeRes")
	}
}

func TestSupersedeAndSearchOptionsHandlers(t *testing.T) {
	h, pool := newTestHandlers(t)
	defer pool.Close()
	ctx := context.Background()
	project := "mcptemporalsearch"
	src := "claude-code"
	sess := "sess-42"
	agent := "Claude Code @ test"
	conf := 0.9

	_, _, err := h.handleCreateEntities(ctx, nil, CreateEntitiesInput{
		Project: project,
		Entities: []entity.EntityInput{
			{
				Name:         "PrimarySvc",
				Type:         "project",
				Observations: []string{"initial port 5432"},
			},
			{
				Name:         "NeighborDB",
				Type:         "tool",
				Observations: []string{"postgresql 17"},
			},
		},
	})
	if err != nil {
		t.Fatalf("handleCreateEntities failed: %v", err)
	}

	_, _, err = h.handleCreateRelations(ctx, nil, CreateRelationsInput{
		Project: project,
		Relations: []entity.RelationInput{
			{From: "PrimarySvc", To: "NeighborDB", RelationType: "DEPENDS_ON"},
		},
	})
	if err != nil {
		t.Fatalf("handleCreateRelations failed: %v", err)
	}

	supRes, _, err := h.handleSupersedeObservation(ctx, nil, SupersedeObservationInput{
		Project:       project,
		EntityName:    "PrimarySvc",
		OldContent:    "initial port 5432",
		NewContent:    "updated port 5433",
		NewConfidence: &conf,
		Source:        &src,
		SessionID:     &sess,
		AgentLabel:    &agent,
	})
	if err != nil {
		t.Fatalf("handleSupersedeObservation failed: %v", err)
	}
	supText := supRes.Content[0].(*mcpgo.TextContent).Text
	if strings.HasPrefix(supText, "error:") {
		t.Fatalf("unexpected error from handleSupersedeObservation: %s", supText)
	}
	if !strings.Contains(supText, "PrimarySvc") || !strings.Contains(supText, "->") {
		t.Fatalf("expected confirmation with entity and old/new IDs, got %q", supText)
	}

	// Non-existent observation returns tool error text rather than Go error.
	errRes, _, err := h.handleSupersedeObservation(ctx, nil, SupersedeObservationInput{
		Project:    project,
		EntityName: "PrimarySvc",
		OldContent: "does not exist",
		NewContent: "never inserted",
	})
	if err != nil {
		t.Fatalf("handleSupersedeObservation error case returned Go error: %v", err)
	}
	if !strings.HasPrefix(errRes.Content[0].(*mcpgo.TextContent).Text, "error:") {
		t.Fatalf("expected error prefix for missing observation, got %q", errRes.Content[0].(*mcpgo.TextContent).Text)
	}

	// Default search hides superseded observations and omits 1-hop neighbors.
	defRes, _, err := h.handleSearch(ctx, nil, SearchInput{
		Project: project,
		Query:   "PrimarySvc",
	})
	if err != nil {
		t.Fatalf("default handleSearch failed: %v", err)
	}
	var defResults []entity.SearchResult
	if err := json.Unmarshal([]byte(defRes.Content[0].(*mcpgo.TextContent).Text), &defResults); err != nil {
		t.Fatalf("decode default search results: %v", err)
	}
	if len(defResults) != 1 {
		t.Fatalf("expected 1 default result, got %d", len(defResults))
	}
	if len(defResults[0].Observations) != 1 || defResults[0].Observations[0] != "updated port 5433" {
		t.Fatalf("expected only active observation, got %v", defResults[0].Observations)
	}
	if len(defResults[0].HistoricalObservations) != 0 {
		t.Fatalf("expected no historical observations by default, got %v", defResults[0].HistoricalObservations)
	}
	if len(defResults[0].RelatedEntities) != 0 {
		t.Fatalf("expected no related entities by default, got %v", defResults[0].RelatedEntities)
	}

	// Expanded temporal search includes superseded observation and 1-hop neighbor.
	extRes, _, err := h.handleSearch(ctx, nil, SearchInput{
		Project:           project,
		Query:             "PrimarySvc",
		IncludeHistorical: true,
		ExpandHops:        1,
	})
	if err != nil {
		t.Fatalf("expanded handleSearch failed: %v", err)
	}
	var extResults []entity.SearchResult
	if err := json.Unmarshal([]byte(extRes.Content[0].(*mcpgo.TextContent).Text), &extResults); err != nil {
		t.Fatalf("decode expanded search results: %v", err)
	}
	if len(extResults) != 1 {
		t.Fatalf("expected 1 expanded result, got %d", len(extResults))
	}
	if len(extResults[0].Observations) != 1 || extResults[0].Observations[0] != "updated port 5433" {
		t.Fatalf("expected active observation in Observations, got %v", extResults[0].Observations)
	}
	if len(extResults[0].HistoricalObservations) != 1 {
		t.Fatalf("expected 1 historical observation, got %v", extResults[0].HistoricalObservations)
	}
	hist := extResults[0].HistoricalObservations[0]
	if hist.Content != "initial port 5432" || hist.ValidFrom == "" || hist.ValidUntil == "" || hist.SupersededBy == nil {
		t.Fatalf("unexpected historical observation: %+v", hist)
	}
	if len(extResults[0].RelatedEntities) != 1 {
		t.Fatalf("expected 1 related entity, got %v", extResults[0].RelatedEntities)
	}
	rel := extResults[0].RelatedEntities[0]
	if rel.Name != "NeighborDB" || rel.Type != "tool" || rel.Relation != "PrimarySvc --DEPENDS_ON--> NeighborDB" {
		t.Fatalf("unexpected related entity: %+v", rel)
	}
	if len(rel.Observations) != 1 || rel.Observations[0] != "postgresql 17" {
		t.Fatalf("unexpected related entity observations: %v", rel.Observations)
	}
}

func TestServerToolRegistration(t *testing.T) {
	h, pool := newTestHandlers(t)
	defer pool.Close()

	server := BuildServer(h)
	if server == nil {
		t.Fatalf("BuildServer returned nil")
	}

	ctx := context.Background()
	st, ct := mcpgo.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()

	client := mcpgo.NewClient(&mcpgo.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()

	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	tools := make(map[string]*mcpgo.Tool, len(list.Tools))
	for _, tool := range list.Tools {
		tools[tool.Name] = tool
	}
	if _, ok := tools["memory_supersede_observation"]; !ok {
		t.Fatalf("expected memory_supersede_observation tool to be registered")
	}
	searchTool, ok := tools["memory_search"]
	if !ok {
		t.Fatalf("expected memory_search tool to be registered")
	}
	if !strings.Contains(searchTool.Description, "include_historical") || !strings.Contains(searchTool.Description, "expand_hops") {
		t.Fatalf("expected memory_search description to mention include_historical and expand_hops, got %q", searchTool.Description)
	}
}
