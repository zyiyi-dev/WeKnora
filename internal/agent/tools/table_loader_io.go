package tools

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Tencent/WeKnora/internal/utils/textencoding"
	"github.com/xuri/excelize/v2"
)

const (
	// Hard bounds protect the Go process against OOM or zip-bomb spreadsheets
	// when loading untrusted CSV/Excel uploads into memory.
	maxTableRows        = 500_000
	maxTableColumns     = 1024
	maxTableMemoryBytes = 128 * 1024 * 1024 // 128 MiB of cell string payloads
)

var (
	errTableRowLimitExceeded    = errors.New("table exceeds maximum supported row count")
	errTableColumnLimitExceeded = errors.New("table exceeds maximum supported column count")
	errTableMemoryLimitExceeded = errors.New("table exceeds maximum supported memory size")
)

type tableCell struct {
	val  string
	null bool
}

type loadedTable struct {
	columns []ColumnInfo
	rows    [][]tableCell
}

func (tbl *loadedTable) schema(tableName, sessionID string) *TableSchema {
	cols := make([]ColumnInfo, len(tbl.columns))
	copy(cols, tbl.columns)
	return &TableSchema{
		TableName: tableName,
		Columns:   cols,
		RowCount:  int64(len(tbl.rows)),
		Metadata: map[string]interface{}{
			"column_count": len(cols),
			"session_id":   sessionID,
		},
	}
}

// loadCSVTable reads a CSV file directly in pure Go (handling UTF-8, BOM,
// UTF-16, GBK/GB18030, Windows-1252/Latin1 via textencoding.NewReader) without
// invoking any external database driver.
func loadCSVTable(ctx context.Context, filename string) (*loadedTable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// filename is a server-created private temp path (or local test fixture).
	f, err := os.Open(filename) //nolint:gosec
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	decoded, _, err := textencoding.NewReader(ctx, f)
	if err != nil {
		return nil, err
	}

	r := csv.NewReader(decoded)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	var rawHeader []string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rec, readErr := r.Read()
		if errors.Is(readErr, io.EOF) {
			return nil, errors.New("csv file is empty")
		}
		if readErr != nil {
			return nil, fmt.Errorf("read csv header: %w", readErr)
		}
		if len(rec) > 0 {
			rec[0] = strings.TrimPrefix(rec[0], "\ufeff")
		}
		if csvRowAllEmpty(rec) {
			continue
		}
		rawHeader = rec
		break
	}
	if len(rawHeader) > maxTableColumns {
		return nil, errTableColumnLimitExceeded
	}
	headerNames := normalizeHeaderNames(rawHeader)
	columns := make([]ColumnInfo, len(headerNames))
	for i, name := range headerNames {
		columns[i] = ColumnInfo{Name: name, Type: "VARCHAR", Nullable: "YES"}
	}

	var rows [][]tableCell
	var memBytes int64
	numCols := len(columns)

	for rowIdx := 0; ; rowIdx++ {
		if rowIdx&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		rec, readErr := r.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("read csv row: %w", readErr)
		}
		if len(rec) == 0 {
			continue
		}
		if len(rows) >= maxTableRows {
			return nil, errTableRowLimitExceeded
		}
		row := make([]tableCell, numCols)
		for c := 0; c < numCols; c++ {
			if c >= len(rec) || rec[c] == "" {
				row[c] = tableCell{null: true}
				continue
			}
			v := rec[c]
			memBytes += int64(len(v))
			if memBytes > maxTableMemoryBytes {
				return nil, errTableMemoryLimitExceeded
			}
			row[c] = tableCell{val: v}
		}
		rows = append(rows, row)
	}

	return &loadedTable{columns: columns, rows: rows}, nil
}

func csvRowAllEmpty(rec []string) bool {
	for _, s := range rec {
		if strings.TrimSpace(s) != "" {
			return false
		}
	}
	return true
}

func normalizeHeaderNames(raw []string) []string {
	used := make(map[string]int, len(raw))
	out := make([]string, len(raw))
	for i, cell := range raw {
		name := cell
		if strings.TrimSpace(name) == "" {
			name = fmt.Sprintf("C%d", i)
		}
		if count, exists := used[name]; exists {
			candidate := fmt.Sprintf("%s_%d", name, count)
			for used[candidate] > 0 {
				count++
				candidate = fmt.Sprintf("%s_%d", name, count)
			}
			used[name] = count + 1
			used[candidate] = 1
			out[i] = candidate
		} else {
			used[name] = 1
			out[i] = name
		}
	}
	return out
}

type parsedSheet struct {
	name    string
	headers []string
	rows    [][]tableCell
}

// parseExcelRangeStartEnd parses a DuckDB-style open-ended range such as
// "A2:D" or "B3:E" into 1-based (startCol, startRow, endCol).
func parseExcelRangeStartEnd(rng string) (startCol, startRow, endCol int, err error) {
	left, right, ok := strings.Cut(strings.TrimSpace(rng), ":")
	if !ok || left == "" || right == "" {
		return 0, 0, 0, fmt.Errorf("invalid excel range %q", rng)
	}
	startCol, startRow, err = excelize.CellNameToCoordinates(left)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("invalid excel range start %q: %w", left, err)
	}
	endCol, err = excelize.ColumnNameToNumber(right)
	if err != nil {
		// Also accept full cell coordinates like "D100" if ever supplied.
		if c, _, coordErr := excelize.CellNameToCoordinates(right); coordErr == nil {
			endCol = c
		} else {
			return 0, 0, 0, fmt.Errorf("invalid excel range end %q: %w", right, err)
		}
	}
	if startCol < 1 || startRow < 1 || endCol < startCol {
		return 0, 0, 0, fmt.Errorf("invalid excel range bounds %q", rng)
	}
	return startCol, startRow, endCol, nil
}

// loadExcelTable reads an OOXML .xlsx workbook purely in Go using excelize,
// honoring pre-validated sheet order, empty-sheet filtering, and detected
// header ranges. Multi-sheet workbooks are unioned by column name and tagged
// with __sheet_name.
func loadExcelTable(
	ctx context.Context,
	filename string,
	sheetNames []string,
	sheetRanges map[string]string,
) (*loadedTable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wb, err := excelize.OpenFile(filename)
	if err != nil {
		return nil, fmt.Errorf("open excel workbook: %w", err)
	}
	defer func() { _ = wb.Close() }()

	parsed := make([]parsedSheet, 0, len(sheetNames))
	var totalRows int
	var memBytes int64

	for _, sheetName := range sheetNames {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sheet, err := readExcelSheet(ctx, wb, sheetName, sheetRanges[sheetName], &totalRows, &memBytes)
		if err != nil {
			return nil, fmt.Errorf("read worksheet %q: %w", sheetName, err)
		}
		if len(sheet.headers) == 0 {
			continue
		}
		parsed = append(parsed, sheet)
	}

	if len(parsed) == 0 {
		return nil, errors.New("excel workbook contains no readable worksheets")
	}

	// Build unified column order matching UNION ALL BY NAME: first sheet's
	// columns followed by __sheet_name, then any new columns introduced by
	// subsequent sheets in appearance order.
	colIndex := make(map[string]int)
	var colNames []string
	addCol := func(name string) error {
		if _, exists := colIndex[name]; exists {
			return nil
		}
		if len(colNames) >= maxTableColumns {
			return errTableColumnLimitExceeded
		}
		colIndex[name] = len(colNames)
		colNames = append(colNames, name)
		return nil
	}

	for i, s := range parsed {
		for _, h := range s.headers {
			if err := addCol(h); err != nil {
				return nil, err
			}
		}
		if i == 0 {
			if err := addCol(excelSheetNameColumn); err != nil {
				return nil, err
			}
		}
	}
	if err := addCol(excelSheetNameColumn); err != nil {
		return nil, err
	}

	columns := make([]ColumnInfo, len(colNames))
	for i, name := range colNames {
		columns[i] = ColumnInfo{Name: name, Type: "VARCHAR", Nullable: "YES"}
	}

	sheetColIdx := colIndex[excelSheetNameColumn]
	allRows := make([][]tableCell, 0, totalRows)
	for _, s := range parsed {
		mapping := make([]int, len(s.headers))
		for i, h := range s.headers {
			mapping[i] = colIndex[h]
		}
		for _, srcRow := range s.rows {
			dst := make([]tableCell, len(columns))
			for i := range dst {
				dst[i].null = true
			}
			for i, cell := range srcRow {
				dst[mapping[i]] = cell
			}
			dst[sheetColIdx] = tableCell{val: s.name}
			allRows = append(allRows, dst)
		}
	}

	return &loadedTable{columns: columns, rows: allRows}, nil
}

func readExcelSheet(
	ctx context.Context,
	wb *excelize.File,
	sheetName string,
	rng string,
	totalRows *int,
	memBytes *int64,
) (parsedSheet, error) {
	rowsIter, err := wb.Rows(sheetName)
	if err != nil {
		return parsedSheet{}, err
	}
	defer func() { _ = rowsIter.Close() }()

	hasRange := strings.TrimSpace(rng) != ""
	var startCol, startRow, endCol int
	if hasRange {
		startCol, startRow, endCol, err = parseExcelRangeStartEnd(rng)
		if err != nil {
			return parsedSheet{}, err
		}
	}

	var headers []string
	var dataRows [][]tableCell
	headerFound := false
	rowNum := 0

	for rowsIter.Next() {
		rowNum++
		if rowNum&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return parsedSheet{}, err
			}
		}
		rawRow, err := rowsIter.Columns()
		if err != nil {
			return parsedSheet{}, err
		}

		if !headerFound {
			if hasRange {
				if rowNum < startRow {
					continue
				}
				// rowNum == startRow (or first available row at/after startRow)
				width := endCol - startCol + 1
				if width > maxTableColumns {
					return parsedSheet{}, errTableColumnLimitExceeded
				}
				slice := sliceRowRange(rawRow, startCol, endCol)
				headers = normalizeHeaderNames(slice)
				headerFound = true
				continue
			}

			// Default mode (no explicit preamble range): find first non-empty row
			// and use its [firstNonEmptyCol..lastNonEmptyCol] span.
			firstCol, lastCol := nonEmptyBounds(rawRow)
			if firstCol == 0 {
				continue
			}
			startCol, endCol = firstCol, lastCol
			width := endCol - startCol + 1
			if width > maxTableColumns {
				return parsedSheet{}, errTableColumnLimitExceeded
			}
			slice := sliceRowRange(rawRow, startCol, endCol)
			headers = normalizeHeaderNames(slice)
			headerFound = true
			continue
		}

		// Data row within [startCol..endCol]
		slice := sliceRowRange(rawRow, startCol, endCol)
		if rowSliceEmpty(slice) {
			// Stop at the first completely empty row within the table's column
			// span so footer notes and stacked secondary tables stay out.
			break
		}
		if *totalRows >= maxTableRows {
			return parsedSheet{}, errTableRowLimitExceeded
		}
		row := make([]tableCell, len(headers))
		for i, v := range slice {
			if v == "" {
				row[i] = tableCell{null: true}
				continue
			}
			*memBytes += int64(len(v))
			if *memBytes > maxTableMemoryBytes {
				return parsedSheet{}, errTableMemoryLimitExceeded
			}
			row[i] = tableCell{val: v}
		}
		dataRows = append(dataRows, row)
		*totalRows++
	}
	if err := rowsIter.Error(); err != nil {
		return parsedSheet{}, err
	}

	return parsedSheet{
		name:    sheetName,
		headers: headers,
		rows:    dataRows,
	}, nil
}

// sliceRowRange extracts 1-based inclusive columns [startCol..endCol] from a
// 0-based excelize row slice.
func sliceRowRange(row []string, startCol, endCol int) []string {
	width := endCol - startCol + 1
	out := make([]string, width)
	for i := 0; i < width; i++ {
		idx := startCol - 1 + i
		if idx >= 0 && idx < len(row) {
			out[i] = row[idx]
		}
	}
	return out
}

// nonEmptyBounds returns 1-based (firstCol, lastCol) of cells with non-empty
// values in row, or (0, 0) if the row has no non-empty cells.
func nonEmptyBounds(row []string) (int, int) {
	first, last := 0, 0
	for i, v := range row {
		if v != "" {
			if first == 0 {
				first = i + 1
			}
			last = i + 1
		}
	}
	return first, last
}

func rowSliceEmpty(cells []string) bool {
	for _, c := range cells {
		if c != "" {
			return false
		}
	}
	return true
}
