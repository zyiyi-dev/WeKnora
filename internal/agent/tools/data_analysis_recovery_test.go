package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestDataAnalysisRegistryRetriesFailedCSVLoad(t *testing.T) {
	ctx := context.Background()
	knowledge := &types.Knowledge{ID: "retry-doc", FileType: "csv", FilePath: "retry.csv"}
	// Empty CSV fails on load; repairing the source allows retry without stale state.
	files := &csvFileService{files: map[string]string{
		knowledge.FilePath: "",
	}}
	tool := testTableTool(knowledge, files, "test-registry-load-retry")
	registry := NewToolRegistry()
	registry.RegisterTool(tool)
	t.Cleanup(func() { tool.Cleanup(ctx) })
	args, err := json.Marshal(QueryTableInput{
		KnowledgeID: knowledge.ID,
		Query: &TableQuery{
			Where:      []TableFilter{{Field: "amount", Op: "eq", Value: new("20")}},
			Aggregates: []TableAggregate{{Fn: "count", As: "total"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	result, err := registry.ExecuteTool(ctx, ToolQueryTable, args)
	if err == nil || result == nil || result.Success || len(tool.loader.tables) != 0 {
		t.Fatalf("first call must fail cleanly without caching: result=%+v err=%v", result, err)
	}
	if strings.Contains(result.Error, knowledge.FilePath) {
		t.Fatal("query_table exposed the internal storage path")
	}

	files.files[knowledge.FilePath] = "id,amount\n1,10\n2,20\n"
	result, err = registry.ExecuteTool(ctx, ToolQueryTable, args)
	if err != nil || result == nil || !result.Success {
		t.Fatalf("retry must load the repaired source: result=%+v err=%v", result, err)
	}
	if !strings.Contains(result.Output, `"total":"1"`) {
		t.Fatalf("unexpected query output: %s", result.Output)
	}
}

func TestLoadFromExcelRetriesFailedLoad(t *testing.T) {
	ctx := context.Background()
	tool := &TableLoader{sessionID: "test-excel-load-retry"}
	t.Cleanup(func() { tool.Cleanup(ctx) })
	path := filepath.Join(t.TempDir(), "retry.xlsx")
	writeWorkbook(t, path, map[string][][]any{
		"Sales": {{"id", "amount"}, {1, 10}},
	}, []string{"Sales"})
	rewriteExcelParts(t, path, func(name string, data []byte) (string, []byte) {
		if strings.HasPrefix(name, "xl/worksheets/sheet") && strings.HasSuffix(name, ".xml") {
			data = []byte(`<worksheet><sheetData>`)
		}
		return name, data
	})

	if _, err := tool.loadFromExcel(ctx, path, "excel_retry"); err == nil {
		t.Fatalf("first call must fail on corrupted worksheet XML")
	}
	writeWorkbook(t, path, map[string][][]any{
		"Sales": {{"id", "amount"}, {1, 10}, {2, 20}},
	}, []string{"Sales"})
	schema, err := tool.loadFromExcel(ctx, path, "excel_retry")
	if err != nil {
		t.Fatalf("retry must load the available workbook: %v", err)
	}
	if schema.RowCount != 2 {
		t.Fatalf("row count = %d, want 2", schema.RowCount)
	}
}

func TestDataAnalysisLoadRecoveryPreservesReuseAndCleanup(t *testing.T) {
	for _, fileType := range []string{"csv", "xlsx"} {
		t.Run(fileType, func(t *testing.T) {
			ctx := context.Background()
			tool := &TableLoader{sessionID: "test-load-lifecycle"}
			path := filepath.Join(t.TempDir(), "data."+fileType)
			var load func(context.Context, string, string) (*TableSchema, error)
			var write func(bool)
			if fileType == "csv" {
				load = tool.loadFromCSV
				write = func(extraRow bool) {
					content := "id,amount\n1,10\n2,20\n"
					if extraRow {
						content += "3,30\n"
					}
					if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				load = tool.loadFromExcel
				write = func(extraRow bool) {
					rows := [][]any{{"id", "amount"}, {1, 10}, {2, 20}}
					if extraRow {
						rows = append(rows, []any{3, 30})
					}
					writeWorkbook(t, path, map[string][][]any{"Sales": rows}, []string{"Sales"})
				}
			}
			t.Cleanup(func() { tool.Cleanup(ctx) })
			write(false)
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := load(canceled, path, "recovering"); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled load must preserve cancellation: %v", err)
			}
			schema, err := load(ctx, path, "recovering")
			if err != nil || schema.RowCount != 2 {
				t.Fatalf("retry after cancellation: schema=%+v err=%v", schema, err)
			}

			// A different table's failed load must not invalidate a ready table.
			if _, err := load(canceled, path, "other"); !errors.Is(err, context.Canceled) {
				t.Fatalf("other table cancellation: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			schema, err = load(ctx, path, "recovering")
			if err != nil || schema.RowCount != 2 {
				t.Fatalf("ready table must be reused with its source missing: schema=%+v err=%v", schema, err)
			}

			tool.Cleanup(ctx)
			if _, err := tool.loadFromTable(ctx, "recovering"); err == nil {
				t.Fatal("cleanup must remove the loaded table")
			}
			tool.Cleanup(ctx)
			write(true)
			schema, err = load(ctx, path, "recovering")
			if err != nil || schema.RowCount != 3 {
				t.Fatalf("load after cleanup must use fresh data: schema=%+v err=%v", schema, err)
			}
		})
	}
}

func TestDataAnalysisCleanupAfterRequestCancellation(t *testing.T) {
	path := writeCSV(t, "aborted.csv", "id,amount", "1,10", "2,20")
	tool := &TableLoader{sessionID: "test-aborted-request"}
	if _, err := tool.loadFromCSV(context.Background(), path, "k_aborted"); err != nil {
		t.Fatalf("initial load: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tool.Cleanup(canceled)

	retryTool := &TableLoader{sessionID: "test-retry-after-abort"}
	defer retryTool.Cleanup(context.Background())
	schema, err := retryTool.loadFromCSV(context.Background(), path, "k_aborted")
	if err != nil {
		t.Fatalf("reload after request cancellation: %v", err)
	}
	if schema.RowCount != 2 {
		t.Fatalf("row count after reload = %d, want 2", schema.RowCount)
	}
}
