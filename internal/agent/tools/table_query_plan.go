package tools

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	tableDecimalScale    = 10
	tableSharePctScale   = 2
	tableNullDisplayText = "<nil>"
)

type tableQueryPlan struct {
	labels     []string
	limit      int
	offset     int
	grouped    bool
	fieldIdxs  []int
	filters    []compiledFilter
	groups     []compiledGroup
	aggregates []compiledAggregate
	orders     []compiledOrder
}

type compiledFilter struct {
	colIdx  int
	op      string
	value   string
	numVal  *big.Rat
	numeric bool
}

type compiledGroup struct {
	colIdx int
	bucket string
}

type compiledAggregate struct {
	fn     string
	colIdx int // -1 for count(*)
	label  string
}

type compiledOrder struct {
	resultPos int // 0-based index into output row
	desc      bool
	numeric   bool
}

type evalValue struct {
	null bool
	str  string
	num  *big.Rat // populated for numeric aggregates or numeric-parsed sort keys
}

func (v evalValue) display() string {
	if v.null {
		return tableNullDisplayText
	}
	return v.str
}

// compileTableQuery validates and compiles a closed TableQuery DSL request into
// a pure-Go execution plan. There is no SQL generation or external driver.
func compileTableQuery(schema *TableSchema, q TableQuery) (*tableQueryPlan, error) {
	if len(q.Where) > 20 || len(q.Fields) > 50 || len(q.GroupBy) > 3 || len(q.Aggregates) > 10 || len(q.OrderBy) > 3 {
		return nil, errors.New("at most 20 filters, 50 fields, 3 groups, 10 aggregates and 3 ordering fields")
	}
	if q.Limit < 0 || q.Limit > 200 || q.Offset < 0 {
		return nil, errors.New("limit must be at most 200 and pagination cannot be negative")
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	if len(schema.Columns) == 0 {
		return nil, errors.New("table has no columns")
	}

	colIndex := make(map[string]int, len(schema.Columns))
	for i, col := range schema.Columns {
		colIndex[col.Name] = i
	}
	resolveCol := func(name string) (int, error) {
		idx, ok := colIndex[name]
		if !ok {
			return -1, fmt.Errorf("unknown field %q; check the exact column names", name)
		}
		return idx, nil
	}

	plan := &tableQueryPlan{
		limit:   q.Limit,
		offset:  q.Offset,
		grouped: len(q.GroupBy) > 0 || len(q.Aggregates) > 0,
	}

	positions := make(map[string]int)
	addLabel := func(label string) error {
		if strings.TrimSpace(label) == "" {
			return fmt.Errorf("invalid or duplicate result field %q", label)
		}
		if _, exists := positions[label]; exists {
			return fmt.Errorf("invalid or duplicate result field %q", label)
		}
		positions[label] = len(plan.labels)
		plan.labels = append(plan.labels, label)
		return nil
	}

	if plan.grouped && len(q.Fields) != 0 {
		return nil, errors.New("use group_by instead of fields for aggregate queries")
	}
	if !plan.grouped {
		fields := q.Fields
		if len(fields) == 0 {
			fields = make([]string, len(schema.Columns))
			for i, c := range schema.Columns {
				fields[i] = c.Name
			}
		}
		for _, name := range fields {
			idx, err := resolveCol(name)
			if err != nil {
				return nil, err
			}
			if err := addLabel(name); err != nil {
				return nil, err
			}
			plan.fieldIdxs = append(plan.fieldIdxs, idx)
		}
	} else {
		for _, g := range q.GroupBy {
			idx, err := resolveCol(g.Field)
			if err != nil {
				return nil, err
			}
			switch g.Bucket {
			case "", "day", "week", "month", "year":
			default:
				return nil, errors.New("bucket must be day, week, month or year")
			}
			if err := addLabel(g.Field); err != nil {
				return nil, err
			}
			plan.groups = append(plan.groups, compiledGroup{colIdx: idx, bucket: g.Bucket})
		}
		aggs := q.Aggregates
		if len(aggs) == 0 {
			aggs = []TableAggregate{{Fn: "count"}}
		}
		for _, a := range aggs {
			colIdx := -1
			if a.Fn != "count" || a.Field != "" {
				var err error
				colIdx, err = resolveCol(a.Field)
				if err != nil {
					return nil, err
				}
			}
			switch a.Fn {
			case "count", "count_distinct", "sum", "avg", "min", "max", "share_pct":
			default:
				return nil, errors.New("unsupported aggregate function")
			}
			label := a.As
			if label == "" {
				label = a.Fn
				if a.Field != "" {
					label += "_" + a.Field
				}
			}
			if err := addLabel(label); err != nil {
				return nil, err
			}
			plan.aggregates = append(plan.aggregates, compiledAggregate{
				fn:     a.Fn,
				colIdx: colIdx,
				label:  label,
			})
		}
	}

	for _, f := range q.Where {
		idx, err := resolveCol(f.Field)
		if err != nil {
			return nil, err
		}
		cf, err := compileFilter(idx, f)
		if err != nil {
			return nil, err
		}
		plan.filters = append(plan.filters, cf)
	}

	for _, o := range q.OrderBy {
		pos, ok := positions[o.Field]
		if !ok {
			return nil, fmt.Errorf("order_by field %q must be a result field", o.Field)
		}
		var desc bool
		switch o.Dir {
		case "", "asc":
			desc = false
		case "desc":
			desc = true
		default:
			return nil, errors.New("order direction must be asc or desc")
		}
		// Numeric ordering applies to text detail columns and group keys;
		// aggregate columns are already typed numerically.
		numeric := o.Numeric && (!plan.grouped || pos < len(plan.groups))
		plan.orders = append(plan.orders, compiledOrder{
			resultPos: pos,
			desc:      desc,
			numeric:   numeric,
		})
	}

	return plan, nil
}

func compileFilter(colIdx int, f TableFilter) (compiledFilter, error) {
	if f.Op == "is_null" || f.Op == "not_null" {
		if f.Value != nil || f.Numeric {
			return compiledFilter{}, errors.New("null checks take neither value nor numeric")
		}
		return compiledFilter{colIdx: colIdx, op: f.Op}, nil
	}
	if f.Value == nil {
		return compiledFilter{}, errors.New("filter requires a literal string value")
	}
	if f.Op == "contains" || f.Op == "starts_with" {
		if f.Numeric {
			return compiledFilter{}, errors.New("text matching cannot use numeric comparison")
		}
		return compiledFilter{colIdx: colIdx, op: f.Op, value: *f.Value}, nil
	}
	switch f.Op {
	case "eq", "ne", "gt", "gte", "lt", "lte":
	default:
		return compiledFilter{}, errors.New("unsupported comparison operator")
	}
	cf := compiledFilter{colIdx: colIdx, op: f.Op, value: *f.Value, numeric: f.Numeric}
	if f.Numeric {
		r, ok := parseTableDecimal(*f.Value)
		if !ok {
			return compiledFilter{}, errors.New("invalid numeric filter value")
		}
		cf.numVal = r
	}
	return cf, nil
}

type resultRow struct {
	values []evalValue
	rowIdx int
}

// execute evaluates the compiled plan against an in-memory loadedTable and
// returns at most plan.limit+1 rows starting at plan.offset so callers can
// detect truncation without materializing an unbounded result.
func (p *tableQueryPlan) execute(ctx context.Context, tbl *loadedTable) ([][]evalValue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 1. Filter matching source row indices.
	matched := make([]int, 0, len(tbl.rows))
	for i, row := range tbl.rows {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		ok, err := p.matchRow(row)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, i)
		}
	}

	// 2. Build projected or aggregated result rows.
	var results []resultRow
	var err error
	if !p.grouped {
		results, err = p.evalDetail(ctx, tbl, matched)
	} else {
		results, err = p.evalGrouped(ctx, tbl, matched)
	}
	if err != nil {
		return nil, err
	}

	// 3. Sort with deterministic tie-breakers.
	if err := p.sortResults(ctx, results); err != nil {
		return nil, err
	}

	// 4. Paginate (limit+1 to detect truncation).
	if p.offset >= len(results) {
		return nil, nil
	}
	end := p.offset + p.limit + 1
	if end > len(results) {
		end = len(results)
	}
	out := make([][]evalValue, 0, end-p.offset)
	for _, r := range results[p.offset:end] {
		out = append(out, r.values)
	}
	return out, nil
}

func (p *tableQueryPlan) matchRow(row []tableCell) (bool, error) {
	for _, f := range p.filters {
		cell := row[f.colIdx]
		switch f.op {
		case "is_null":
			if !cell.null {
				return false, nil
			}
		case "not_null":
			if cell.null {
				return false, nil
			}
		case "contains":
			if cell.null || !strings.Contains(cell.val, f.value) {
				return false, nil
			}
		case "starts_with":
			if cell.null || !strings.HasPrefix(cell.val, f.value) {
				return false, nil
			}
		default:
			if cell.null {
				return false, nil
			}
			var cmp int
			if f.numeric {
				trimmed := strings.TrimSpace(cell.val)
				if trimmed == "" {
					return false, nil
				}
				r, ok := parseTableDecimal(trimmed)
				if !ok {
					return false, errors.New("invalid numeric cell value")
				}
				cmp = r.Cmp(f.numVal)
			} else {
				cmp = strings.Compare(cell.val, f.value)
			}
			if !compareOp(cmp, f.op) {
				return false, nil
			}
		}
	}
	return true, nil
}

func compareOp(cmp int, op string) bool {
	switch op {
	case "eq":
		return cmp == 0
	case "ne":
		return cmp != 0
	case "gt":
		return cmp > 0
	case "gte":
		return cmp >= 0
	case "lt":
		return cmp < 0
	case "lte":
		return cmp <= 0
	default:
		return false
	}
}

func (p *tableQueryPlan) evalDetail(ctx context.Context, tbl *loadedTable, matched []int) ([]resultRow, error) {
	results := make([]resultRow, 0, len(matched))
	for i, rowIdx := range matched {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		src := tbl.rows[rowIdx]
		vals := make([]evalValue, len(p.fieldIdxs))
		for j, colIdx := range p.fieldIdxs {
			c := src[colIdx]
			if c.null {
				vals[j] = evalValue{null: true}
			} else {
				vals[j] = evalValue{str: c.val}
			}
		}
		results = append(results, resultRow{values: vals, rowIdx: rowIdx})
	}
	return results, nil
}

type aggState struct {
	count    int64
	distinct map[string]struct{}
	sum      *big.Rat
	numCount int64
	minVal   *big.Rat
	maxVal   *big.Rat
}

type groupBucket struct {
	keys   []evalValue
	states []aggState
}

func (p *tableQueryPlan) evalGrouped(ctx context.Context, tbl *loadedTable, matched []int) ([]resultRow, error) {
	groupsByKey := make(map[string]*groupBucket)
	var groupOrder []*groupBucket

	newBucket := func(keys []evalValue) *groupBucket {
		states := make([]aggState, len(p.aggregates))
		for i, a := range p.aggregates {
			if a.fn == "count_distinct" {
				states[i].distinct = make(map[string]struct{})
			}
		}
		return &groupBucket{keys: keys, states: states}
	}

	if len(p.groups) == 0 {
		b := newBucket(nil)
		groupOrder = append(groupOrder, b)
		for i, rowIdx := range matched {
			if i&1023 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if err := p.accumulateAggregates(b.states, tbl.rows[rowIdx]); err != nil {
				return nil, err
			}
		}
	} else {
		for i, rowIdx := range matched {
			if i&1023 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			src := tbl.rows[rowIdx]
			keys, encodedKey, err := p.evalGroupKey(src)
			if err != nil {
				return nil, err
			}
			b, ok := groupsByKey[encodedKey]
			if !ok {
				b = newBucket(keys)
				groupsByKey[encodedKey] = b
				groupOrder = append(groupOrder, b)
			}
			if err := p.accumulateAggregates(b.states, src); err != nil {
				return nil, err
			}
		}
	}

	// Precompute grand totals for any share_pct aggregates.
	shareTotals := make([]*big.Rat, len(p.aggregates))
	for ai, a := range p.aggregates {
		if a.fn != "share_pct" {
			continue
		}
		var total *big.Rat
		for _, b := range groupOrder {
			if b.states[ai].sum != nil {
				if total == nil {
					total = new(big.Rat)
				}
				total.Add(total, b.states[ai].sum)
			}
		}
		shareTotals[ai] = total
	}

	results := make([]resultRow, 0, len(groupOrder))
	hundred := big.NewRat(100, 1)
	for gi, b := range groupOrder {
		vals := make([]evalValue, 0, len(p.groups)+len(p.aggregates))
		vals = append(vals, b.keys...)
		for ai, a := range p.aggregates {
			st := &b.states[ai]
			switch a.fn {
			case "count":
				r := new(big.Rat).SetInt64(st.count)
				vals = append(vals, evalValue{str: strconv.FormatInt(st.count, 10), num: r})
			case "count_distinct":
				n := int64(len(st.distinct))
				r := new(big.Rat).SetInt64(n)
				vals = append(vals, evalValue{str: strconv.FormatInt(n, 10), num: r})
			case "sum":
				if st.sum == nil {
					vals = append(vals, evalValue{null: true})
				} else {
					vals = append(vals, evalValue{str: formatTableRat(st.sum, tableDecimalScale), num: st.sum})
				}
			case "avg":
				if st.numCount == 0 || st.sum == nil {
					vals = append(vals, evalValue{null: true})
				} else {
					avg := new(big.Rat).Quo(st.sum, new(big.Rat).SetInt64(st.numCount))
					vals = append(vals, evalValue{str: formatTableRat(avg, tableDecimalScale), num: avg})
				}
			case "min":
				if st.minVal == nil {
					vals = append(vals, evalValue{null: true})
				} else {
					vals = append(vals, evalValue{str: formatTableRat(st.minVal, tableDecimalScale), num: st.minVal})
				}
			case "max":
				if st.maxVal == nil {
					vals = append(vals, evalValue{null: true})
				} else {
					vals = append(vals, evalValue{str: formatTableRat(st.maxVal, tableDecimalScale), num: st.maxVal})
				}
			case "share_pct":
				total := shareTotals[ai]
				if st.sum == nil || total == nil || total.Sign() == 0 {
					vals = append(vals, evalValue{null: true})
				} else {
					pct := new(big.Rat).Mul(st.sum, hundred)
					pct.Quo(pct, total)
					roundedStr := formatTableRat(pct, tableSharePctScale)
					roundedRat, _ := parseTableDecimal(roundedStr)
					vals = append(vals, evalValue{str: roundedStr, num: roundedRat})
				}
			}
		}
		results = append(results, resultRow{values: vals, rowIdx: gi})
	}
	return results, nil
}

func (p *tableQueryPlan) evalGroupKey(row []tableCell) ([]evalValue, string, error) {
	keys := make([]evalValue, len(p.groups))
	var keyBuf strings.Builder
	for i, g := range p.groups {
		c := row[g.colIdx]
		if c.null {
			keys[i] = evalValue{null: true}
			keyBuf.WriteString("\x00N\x00")
			continue
		}
		val := c.val
		if g.bucket != "" {
			trimmed := strings.TrimSpace(val)
			if trimmed == "" {
				keys[i] = evalValue{null: true}
				keyBuf.WriteString("\x00N\x00")
				continue
			}
			bucketed, err := bucketDateValue(trimmed, g.bucket)
			if err != nil {
				return nil, "", err
			}
			val = bucketed
		}
		keys[i] = evalValue{str: val}
		keyBuf.WriteString("\x00V")
		keyBuf.WriteString(strconv.Itoa(len(val)))
		keyBuf.WriteByte(':')
		keyBuf.WriteString(val)
	}
	return keys, keyBuf.String(), nil
}

func (p *tableQueryPlan) accumulateAggregates(states []aggState, row []tableCell) error {
	for i, a := range p.aggregates {
		st := &states[i]
		switch a.fn {
		case "count":
			if a.colIdx < 0 {
				st.count++
			} else if !row[a.colIdx].null {
				st.count++
			}
		case "count_distinct":
			c := row[a.colIdx]
			if !c.null {
				st.distinct[c.val] = struct{}{}
			}
		case "sum", "avg", "min", "max", "share_pct":
			c := row[a.colIdx]
			if c.null {
				continue
			}
			trimmed := strings.TrimSpace(c.val)
			if trimmed == "" {
				continue
			}
			r, ok := parseTableDecimal(trimmed)
			if !ok {
				return errors.New("invalid numeric cell value")
			}
			switch a.fn {
			case "sum", "avg", "share_pct":
				if st.sum == nil {
					st.sum = new(big.Rat)
				}
				st.sum.Add(st.sum, r)
				st.numCount++
			case "min":
				if st.minVal == nil || r.Cmp(st.minVal) < 0 {
					st.minVal = r
				}
			case "max":
				if st.maxVal == nil || r.Cmp(st.maxVal) > 0 {
					st.maxVal = r
				}
			}
		}
	}
	return nil
}

func (p *tableQueryPlan) sortResults(ctx context.Context, results []resultRow) error {
	if len(results) <= 1 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Pre-parse any numeric order keys so parse failures surface cleanly and
	// aren't recomputed O(N log N) times.
	var numericSortKeys [][]*big.Rat
	for oi, o := range p.orders {
		if !o.numeric {
			continue
		}
		if numericSortKeys == nil {
			numericSortKeys = make([][]*big.Rat, len(p.orders))
		}
		col := make([]*big.Rat, len(results))
		for ri, r := range results {
			v := r.values[o.resultPos]
			if v.null {
				continue
			}
			trimmed := strings.TrimSpace(v.str)
			if trimmed == "" {
				continue
			}
			rat, ok := parseTableDecimal(trimmed)
			if !ok {
				return errors.New("invalid numeric sort value")
			}
			col[ri] = rat
		}
		numericSortKeys[oi] = col
	}

	// Track original index alongside each row so pre-parsed numeric keys stay
	// aligned during sort.
	type indexedRow struct {
		row resultRow
		idx int
	}
	indexed := make([]indexedRow, len(results))
	for i, r := range results {
		indexed[i] = indexedRow{row: r, idx: i}
	}

	sort.SliceStable(indexed, func(i, j int) bool {
		a, b := indexed[i], indexed[j]
		for oi, o := range p.orders {
			var cmp int
			if o.numeric {
				ra, rb := numericSortKeys[oi][a.idx], numericSortKeys[oi][b.idx]
				if ra == nil && rb == nil {
					continue
				}
				if ra == nil {
					return false // NULLS LAST
				}
				if rb == nil {
					return true // NULLS LAST
				}
				cmp = ra.Cmp(rb)
			} else {
				va, vb := a.row.values[o.resultPos], b.row.values[o.resultPos]
				if va.null && vb.null {
					continue
				}
				if va.null {
					return false // NULLS LAST
				}
				if vb.null {
					return true // NULLS LAST
				}
				if va.num != nil && vb.num != nil {
					cmp = va.num.Cmp(vb.num)
				} else {
					cmp = strings.Compare(va.str, vb.str)
				}
			}
			if cmp != 0 {
				if o.desc {
					return cmp > 0
				}
				return cmp < 0
			}
		}

		// Deterministic tie-breakers matching the prior SQL engine:
		// detail rows preserve source order; grouped rows sort by group keys.
		if !p.grouped {
			return a.row.rowIdx < b.row.rowIdx
		}
		for gi := 0; gi < len(p.groups); gi++ {
			va, vb := a.row.values[gi], b.row.values[gi]
			if va.null && vb.null {
				continue
			}
			if va.null {
				return false
			}
			if vb.null {
				return true
			}
			if cmp := strings.Compare(va.str, vb.str); cmp != 0 {
				return cmp < 0
			}
		}
		return a.row.rowIdx < b.row.rowIdx
	})

	for i, item := range indexed {
		results[i] = item.row
	}
	return nil
}

// parseTableDecimal parses an exact decimal string (optional sign, digits,
// optional fractional part, optional scientific exponent). Rejects fractions
// like "1/2", whitespace, NaN, Inf, or arbitrary text.
func parseTableDecimal(raw string) (*big.Rat, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "/ \t\r\n_") {
		return nil, false
	}
	if !isStrictDecimalLiteral(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, false
	}
	return r, true
}

func isStrictDecimalLiteral(s string) bool {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			expDigits++
		}
		if expDigits == 0 {
			return false
		}
	}
	return i == len(s)
}

func formatTableRat(r *big.Rat, scale int) string {
	s := r.FloatString(scale)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "-0" || s == "" {
		return "0"
	}
	return s
}

var tableDateLayouts = []string{
	"2006-01-02",
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006/01/02",
	"2006/01/02 15:04:05",
}

func bucketDateValue(s, bucket string) (string, error) {
	var parsed time.Time
	var ok bool
	for _, layout := range tableDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			parsed = t
			ok = true
			break
		}
	}
	if !ok {
		return "", errors.New("invalid date value")
	}
	switch bucket {
	case "day":
		return parsed.Format("2006-01-02"), nil
	case "week":
		// Match ISO week Monday truncation (same as SQL date_trunc('week', ...)).
		offset := (int(parsed.Weekday()) + 6) % 7
		monday := parsed.AddDate(0, 0, -offset)
		return monday.Format("2006-01-02"), nil
	case "month":
		return fmt.Sprintf("%04d-%02d-01", parsed.Year(), parsed.Month()), nil
	case "year":
		return fmt.Sprintf("%04d-01-01", parsed.Year()), nil
	default:
		return "", errors.New("unsupported date bucket")
	}
}
