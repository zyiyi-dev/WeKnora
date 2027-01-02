package tools

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// writeWorkbook builds a minimal .xlsx with the given sheet -> rows layout.
// Each inner row is a list of cell values; the first row of each sheet is
// treated as the header.
func writeWorkbook(t *testing.T, path string, sheets map[string][][]any, sheetOrder []string) {
	t.Helper()
	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	// Start from a clean slate: we'll add our own sheets in the order
	// requested and delete the default Sheet1 at the end if it isn't used.
	for idx, name := range sheetOrder {
		if _, err := f.NewSheet(name); err != nil {
			t.Fatalf("new sheet %q: %v", name, err)
		}
		rows := sheets[name]
		for r, row := range rows {
			for c, val := range row {
				cell, err := excelize.CoordinatesToCellName(c+1, r+1)
				if err != nil {
					t.Fatalf("coord (%d,%d): %v", c, r, err)
				}
				if err := f.SetCellValue(name, cell, val); err != nil {
					t.Fatalf("set cell %s on sheet %q: %v", cell, name, err)
				}
			}
		}
		if idx == 0 {
			sheetIdx, err := f.GetSheetIndex(name)
			if err != nil {
				t.Fatalf("get sheet index %q: %v", name, err)
			}
			f.SetActiveSheet(sheetIdx)
		}
	}

	// Delete the default "Sheet1" that excelize.NewFile() creates, unless
	// the caller explicitly asked for one.
	if _, explicit := sheets["Sheet1"]; !explicit {
		if err := f.DeleteSheet("Sheet1"); err != nil {
			t.Fatalf("delete default Sheet1: %v", err)
		}
	}

	if err := f.SaveAs(path); err != nil {
		t.Fatalf("save workbook: %v", err)
	}
}

// TestLoadFromExcel_MultiSheet is the end-to-end guard for issue #1007:
// given a workbook with 2 sheets of different schemas, every row from every
// sheet must land in the table, and the __sheet_name column must
// correctly identify each row's origin.
func TestLoadFromExcel_MultiSheet(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "multi_sheet.xlsx")

	writeWorkbook(t, path,
		map[string][][]any{
			"Sales": {
				{"id", "amount"},
				{1, 100},
				{2, 250},
			},
			"Inventory": {
				{"sku", "stock"},
				{"A", 5},
				{"B", 12},
				{"C", 7},
			},
		},
		[]string{"Sales", "Inventory"},
	)

	tool := &TableLoader{sessionID: "test-multi-sheet"}
	ctx := context.Background()
	schema, err := tool.loadFromExcel(ctx, path, "t_multi_sheet")
	require.NoError(t, err)
	t.Cleanup(func() { tool.Cleanup(ctx) })

	require.EqualValues(t, 5, schema.RowCount)

	colSet := map[string]bool{}
	for _, c := range schema.Columns {
		colSet[c.Name] = true
	}
	for _, want := range []string{"id", "amount", "sku", "stock", excelSheetNameColumn} {
		require.True(t, colSet[want], "expected column %q in %v", want, schema.Columns)
	}

	grouped, err := tool.Query(ctx, schema, TableQuery{
		GroupBy: []TableGroup{{Field: excelSheetNameColumn}},
		OrderBy: []TableOrder{{Field: excelSheetNameColumn}},
	})
	require.NoError(t, err)
	require.Equal(t, []map[string]string{
		{excelSheetNameColumn: "Inventory", "count": "3"},
		{excelSheetNameColumn: "Sales", "count": "2"},
	}, grouped.Data["rows"])

	invNull, err := tool.Query(ctx, schema, TableQuery{
		Where: []TableFilter{
			{Field: excelSheetNameColumn, Op: "eq", Value: new("Inventory")},
			{Field: "amount", Op: "is_null"},
		},
		Aggregates: []TableAggregate{{Fn: "count"}},
	})
	require.NoError(t, err)
	require.Equal(t, []map[string]string{{"count": "3"}}, invNull.Data["rows"])
}

func TestLoadFromExcel_SingleSheet(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "single.xlsx")

	writeWorkbook(t, path,
		map[string][][]any{
			"Data": {
				{"name", "value"},
				{"alpha", 1},
				{"beta", 2},
			},
		},
		[]string{"Data"},
	)

	tool := &TableLoader{sessionID: "test-single-sheet"}
	ctx := context.Background()
	schema, err := tool.loadFromExcel(ctx, path, "t_single")
	require.NoError(t, err)
	t.Cleanup(func() { tool.Cleanup(ctx) })

	require.EqualValues(t, 2, schema.RowCount)
	res, err := tool.Query(ctx, schema, TableQuery{
		GroupBy: []TableGroup{{Field: excelSheetNameColumn}},
	})
	require.NoError(t, err)
	require.Equal(t, []map[string]string{{excelSheetNameColumn: "Data", "count": "2"}}, res.Data["rows"])
}

func TestLoadFromExcel_QuotedSheetName(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "quoted.xlsx")
	sheet := "Q1'24"

	writeWorkbook(t, path,
		map[string][][]any{
			sheet: {
				{"metric", "value"},
				{"revenue", 42},
			},
		},
		[]string{sheet},
	)

	tool := &TableLoader{sessionID: "test-quoted-sheet"}
	ctx := context.Background()
	schema, err := tool.loadFromExcel(ctx, path, "t_quoted")
	require.NoError(t, err)
	t.Cleanup(func() { tool.Cleanup(ctx) })

	res, err := tool.Query(ctx, schema, TableQuery{
		Fields: []string{"metric", "value", excelSheetNameColumn},
	})
	require.NoError(t, err)
	require.Equal(t, []map[string]string{
		{"metric": "revenue", "value": "42", excelSheetNameColumn: sheet},
	}, res.Data["rows"])
}
