package tools

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadFromExcelPureGoSheetDiscovery(t *testing.T) {
	for _, firstSheet := range []string{"Cover", "Empty", "Data"} {
		t.Run(firstSheet, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "workbook.xlsx")
			sheets := map[string][][]any{
				"Cover":    {{"Report title"}},
				"Empty":    {},
				"Data":     {{"id", "amount"}, {1, 100}},
				"Q1'24 数据": {{"id", "amount"}, {2, 250}},
			}
			order := []string{firstSheet}
			if firstSheet != "Data" {
				order = append(order, "Data")
			}
			order = append(order, "Q1'24 数据")
			writeWorkbook(t, file, sheets, order)
			tool := &TableLoader{sessionID: "sheet-discovery"}
			schema, err := tool.loadFromExcel(context.Background(), file, "workbook")
			require.NoError(t, err)
			require.EqualValues(t, 2, schema.RowCount)
			result, err := tool.Query(context.Background(), schema, TableQuery{
				Fields: []string{"id", "amount", "__sheet_name"}, OrderBy: []TableOrder{{Field: "id"}},
			})
			require.NoError(t, err)
			require.Equal(t, []map[string]string{
				{"id": "1", "amount": "100", "__sheet_name": "Data"},
				{"id": "2", "amount": "250", "__sheet_name": "Q1'24 数据"},
			}, result.Data["rows"])
		})
	}
}

func TestListExcelSheetsPreservesWorkbookOrder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "metadata.xlsx")
	writeWorkbook(t, file, map[string][][]any{
		"Second": {{"id"}, {2}}, "First": {{"id"}, {1}},
	}, []string{"Second", "First"})
	tool := &TableLoader{}
	names, err := tool.listExcelSheets(context.Background(), file)
	require.NoError(t, err)
	require.Equal(t, []string{"Second", "First"}, names)
}

func TestLoadFromExcelRejectsInvalidWorkbookXML(t *testing.T) {
	for _, raw := range []string{
		`<workbook><sheets>`,
		`<workbook><sheets/></workbook>`,
		`<notWorkbook/>`,
		`<workbook><sheets><sheet name=""/></sheets></workbook>`,
	} {
		t.Run(raw, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "broken.xlsx")
			writeWorkbook(t, file, map[string][][]any{"Data": {{"id"}, {1}}}, []string{"Data"})
			rewriteExcelParts(t, file, func(name string, data []byte) (string, []byte) {
				if name == "xl/workbook.xml" {
					data = []byte(raw)
				}
				return name, data
			})
			tool := &TableLoader{}
			_, err := tool.loadFromExcel(context.Background(), file, "broken")
			require.ErrorContains(t, err, "enumerate Excel worksheets")
			require.Nil(t, tool.tables["broken"])
		})
	}
}
