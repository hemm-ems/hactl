package cmd

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// TestMCPParallelToolCallsMatchSerial — D-391: ten tool calls, reads and
// writes mixed, sent at once to one MCP server answer exactly what each
// answers alone. Run under -race (CI's unit tier does) it also fails on a
// data race anywhere a call touches shared state.
//
// The server serializes the runs (internal/mcpserver runMu) because the
// command layer still keeps per-invocation state in package variables — the
// cmdglobals ledger counts them — and in the cobra command tree itself. This
// test is what removing runMu has to pass: it is green today because of the
// lock, and it is the proof the lock can go once that state is gone.
func TestMCPParallelToolCallsMatchSerial(t *testing.T) {
	ts := startCmdServer(t, map[string]any{
		"config/area_registry/list": []map[string]any{
			{"area_id": "kitchen", "name": "Kitchen", "floor_id": nil, "labels": []string{}, "aliases": []string{}},
		},
		"config/floor_registry/list": []map[string]any{
			{"floor_id": "ground", "name": "Ground", "level": 0, "aliases": []string{}},
		},
		"config/label_registry/list": []map[string]any{
			{"label_id": "energy", "name": "Energy", "color": nil, "icon": nil, "description": nil},
		},
		"config/entity_registry/list":  []map[string]any{},
		"config/device_registry/list":  []map[string]any{},
		"config/label_registry/create": map[string]any{"label_id": "garden", "name": "Garden"},
		"config/area_registry/create":  map[string]any{"area_id": "hall", "name": "Hall"},
	}, nil)

	calls := []string{
		"area ls",
		"floor ls",
		"label ls --json",
		"label create Garden",
		"label create Garden --confirm",
		"area create Hall --confirm",
		"area delete kitchen",
		"floor create Attic --level 2",
		"version",
		"label ls",
	}

	t.Cleanup(func() { rootCmd.SetContext(context.Background()) })
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	srv := mcpserver.NewServer(mcpserver.Options{
		Runner: RunWithOutputContext, Resolve: ResolveMCP,
		AllowWrites: true, NoManualInject: true, Dir: ts.dir, Version: "test",
	})
	ss, err := srv.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Wait() }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	call := func(command string) (string, error) {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "hactl", Arguments: map[string]any{"command": command}})
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		if res.IsError {
			sb.WriteString("[isError] ")
		}
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String(), nil
	}

	serial := make([]string, len(calls))
	for i, c := range calls {
		out, err := call(c)
		if err != nil {
			t.Fatalf("serial %q: %v", c, err)
		}
		if out == "" {
			t.Fatalf("serial %q answered nothing — the comparison below would be vacuous", c)
		}
		serial[i] = out
	}

	for round := range 3 {
		parallel := make([]string, len(calls))
		errs := make([]error, len(calls))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, c := range calls {
			wg.Go(func() {
				<-start
				parallel[i], errs[i] = call(c)
			})
		}
		close(start)
		wg.Wait()
		for i, c := range calls {
			if errs[i] != nil {
				t.Errorf("round %d, parallel %q: %v", round, c, errs[i])
				continue
			}
			if parallel[i] != serial[i] {
				t.Errorf("round %d: %q answered differently in parallel\nserial:\n%s\nparallel:\n%s", round, c, serial[i], parallel[i])
			}
		}
	}
}
