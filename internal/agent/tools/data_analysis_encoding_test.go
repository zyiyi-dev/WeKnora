package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestLoadFromCSVTextEncodings(t *testing.T) {
	chinese := "id,name,note\r\n001,苹果,\"第一行\n第二行\"\r\n002,香蕉,正常\r\n"
	encode := func(enc encoding.Encoding, value string) []byte {
		t.Helper()
		data, err := enc.NewEncoder().Bytes([]byte(value))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tests := []struct {
		name               string
		data               []byte
		wantName, wantNote string
	}{
		{"GBK", encode(simplifiedchinese.GBK, chinese), "苹果", "第一行\n第二行"},
		{"GB18030", encode(simplifiedchinese.GB18030, strings.ReplaceAll(chinese, "苹果", "苹果🍎")), "苹果🍎", "第一行\n第二行"},
		{"UTF16LE", encode(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), chinese), "苹果", "第一行\n第二行"},
		{"UTF16BE", encode(unicode.UTF16(unicode.BigEndian, unicode.UseBOM), chinese), "苹果", "第一行\n第二行"},
		{"UTF8", []byte(chinese), "苹果", "第一行\n第二行"},
		{"UTF8 BOM", append([]byte{0xef, 0xbb, 0xbf}, []byte(chinese)...), "苹果", "第一行\n第二行"},
		{
			"Windows1252",
			[]byte("id,name,note\n001,caf\xe9,\x93Quoted\x94 text \x96 costs 5 \x80.\n002,other,normal\n"),
			"café", "“Quoted” text – costs 5 €.",
		},
		{"Latin1", []byte("id,name,note\n001,caf\xe9,\x81\n002,other,normal\n"), "café", "\u0081"},
		{
			"late GBK",
			encode(simplifiedchinese.GBK, "id,name,note\n001,apple,"+strings.Repeat("a", 128*1024)+"中文\n002,香蕉,正常\n"),
			"apple", strings.Repeat("a", 128*1024) + "中文",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "source.csv")
			if err := os.WriteFile(path, tt.data, 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := WithOutputBudget(context.Background(), maxTableOutputBytes)
			tool := &TableLoader{sessionID: "encoding-test"}
			t.Cleanup(func() { tool.Cleanup(ctx) })
			schema, err := tool.loadFromCSV(ctx, path, "encoded")
			if err != nil {
				t.Fatalf("loadFromCSV: %v", err)
			}
			if schema.RowCount != 2 {
				t.Fatalf("row count=%d, want 2", schema.RowCount)
			}
			res, err := tool.Query(ctx, schema, TableQuery{
				Fields: []string{"id", "name", "note"},
				Where:  []TableFilter{{Field: "id", Op: "eq", Value: new("001")}},
			})
			if err != nil || !res.Success {
				t.Fatalf("Query failed: res=%+v err=%v", res, err)
			}
			rows := res.Data["rows"].([]map[string]string)
			if len(rows) != 1 || rows[0]["id"] != "001" ||
				rows[0]["name"] != tt.wantName || rows[0]["note"] != tt.wantNote {
				t.Fatalf("cell data mismatch: rows=%+v", rows)
			}
			for _, column := range schema.Columns {
				if column.Type != "VARCHAR" {
					t.Errorf("column %s type=%s, want VARCHAR", column.Name, column.Type)
				}
			}
			original, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(original, tt.data) {
				t.Fatal("loading changed the original file")
			}
		})
	}
}

func TestDataAnalysisRegistryLoadsGBKKnowledge(t *testing.T) {
	data, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("id,name\n001,苹果\n002,香蕉\n"))
	if err != nil {
		t.Fatal(err)
	}
	doc := &types.Knowledge{ID: "gbk-doc", FileType: "csv", FilePath: "source.csv"}
	files := &csvFileService{files: map[string]string{doc.FilePath: string(data)}}
	tool := testTableTool(doc, files, "gbk-registry-test")
	ctx := context.Background()
	t.Cleanup(func() { tool.Cleanup(ctx) })
	registry := NewToolRegistry()
	registry.RegisterTool(tool)
	args, err := json.Marshal(QueryTableInput{
		KnowledgeID: doc.ID,
		Query: &TableQuery{
			Fields: []string{"id", "name"},
			Where:  []TableFilter{{Field: "name", Op: "eq", Value: new("苹果")}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := registry.ExecuteTool(ctx, ToolQueryTable, args)
	if err != nil || result == nil || !result.Success {
		t.Fatalf("ExecuteTool: result=%+v err=%v", result, err)
	}
	if !strings.Contains(result.Output, `"id":"001"`) || !strings.Contains(result.Output, `"name":"苹果"`) {
		t.Fatalf("unexpected query output: %s", result.Output)
	}
	if files.files[doc.FilePath] != string(data) {
		t.Fatal("loading changed the stored file")
	}
}

func TestCSVLoadingRespectsCancellationAndDoesNotLeakTempFiles(t *testing.T) {
	data, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("id,name\n001,苹果\n"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "source.csv")
	outputDir := t.TempDir()
	t.Setenv("TMPDIR", outputDir)
	t.Setenv("TMP", outputDir)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := loadCSVTable(canceled, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was lost: %v", err)
	}
	entries, err := os.ReadDir(outputDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary files leaked: entries=%v err=%v", entries, err)
	}
}
