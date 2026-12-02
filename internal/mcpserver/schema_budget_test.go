package mcpserver

import (
	"context"
	"encoding/json"
	"sort"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestToolsListSizeBudget — суммарный размер ответа tools/list MCP должен
// быть строго < 40 КБ (с запасом под ~48 КБ eager-лимит agy.exe при
// fallback из Lazy в Eager на Windows).
func TestToolsListSizeBudget(t *testing.T) {
	t.Setenv("TG_AGENT_HOME", t.TempDir())
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := New()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	cl := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := cl.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) < 35 {
		t.Fatalf("expected >= 35 tools, got %d", len(res.Tools))
	}

	full, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal ListToolsResult: %v", err)
	}

	type entry struct {
		name string
		size int
	}
	var entries []entry
	for _, tool := range res.Tools {
		b, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("marshal %s: %v", tool.Name, err)
		}
		entries = append(entries, entry{name: tool.Name, size: len(b)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].size > entries[j].size })
	t.Logf("tools=%d full_list_bytes=%d", len(res.Tools), len(full))
	for i := 0; i < min(5, len(entries)); i++ {
		t.Logf("  #%d %s: %d B", i+1, entries[i].name, entries[i].size)
	}

	const maxBudget = 40000
	if len(full) >= maxBudget {
		t.Fatalf("tools/list size %d B must be < %d B", len(full), maxBudget)
	}
}
