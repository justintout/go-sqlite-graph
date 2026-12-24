package graph

import (
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"

	"zombiezen.com/go/sqlite"
)

// bfsScratch holds reusable per-query bitsets and frontier buffers.
// Bitsets are kept zeroed between queries by clearing only touched words, so
// shallow traversals on large graphs run in O(reached) rather than O(N/64).
type bfsScratch struct {
	expanded   []uint64
	reached    []uint64
	nextSeen   []uint64
	expWords   []uint32
	reachWords []uint32
	cur        []uint32
	next       []uint32
	out        []uint32
}

var scratchPool = sync.Pool{
	New: func() any { return &bfsScratch{} },
}

func growWords(buf []uint64, words int) []uint64 {
	if len(buf) >= words {
		return buf
	}
	if cap(buf) >= words {
		old := len(buf)
		buf = buf[:words]
		clear(buf[old:])
		return buf
	}
	grown := make([]uint64, words)
	return grown
}

func (q *Query) exec(idx *memIndex, conn *sqlite.Conn) (*Result, error) {
	slots, sc, err := q.evalSlots(idx, conn)
	if sc != nil {
		defer scratchPool.Put(sc)
	}
	if err != nil {
		return nil, err
	}
	return buildResult(idx, slots, q, conn)
}

func (q *Query) execCount(idx *memIndex, conn *sqlite.Conn) (int64, error) {
	slots, sc, err := q.evalSlots(idx, conn)
	if sc != nil {
		defer scratchPool.Put(sc)
	}
	if err != nil {
		return 0, err
	}
	return int64(len(slots)), nil
}

func (q *Query) evalSlots(idx *memIndex, conn *sqlite.Conn) ([]uint32, *bfsScratch, error) {
	sc := scratchPool.Get().(*bfsScratch)
	sc.out = sc.out[:0]

	slots, err := evalStart(idx, q, sc, conn)
	if err != nil || len(slots) == 0 {
		return nil, sc, err
	}

	for _, r := range q.rels {
		slots, err = evalStep(idx, slots, r, sc, conn)
		if err != nil || len(slots) == 0 {
			return nil, sc, err
		}
	}
	return slots, sc, nil
}

// evalStart resolves Match(label) + Where(...) using the most selective index.
func evalStart(idx *memIndex, q *Query, sc *bfsScratch, conn *sqlite.Conn) ([]uint32, error) {
	lid, ok := idx.labelToID[q.matchLabel]
	if !ok {
		return nil, nil
	}

	// Fast path: equality on id.
	for i, w := range q.wheres {
		if !w.isJSON && w.field == "id" && (w.op == "=" || w.op == "IS") {
			if id, ok := toInt64(w.value); ok {
				u, exists := idx.idToSlot(id)
				if !exists || !idx.isAlive(u) || !idx.hasLabel(u, lid) {
					return nil, nil
				}
				if matchesAllExcept(idx, u, q.wheres, i, conn) {
					sc.out = append(sc.out[:0], u)
					return sc.out, nil
				}
				return nil, nil
			}
		}
	}

	// Fast path: equality on name (O(1) hash lookup).
	for i, w := range q.wheres {
		if !w.isJSON && w.field == "name" && (w.op == "=" || w.op == "IS") {
			if name, ok := w.value.(string); ok {
				entry, found := idx.nameOne[name]
				if !found {
					return nil, nil
				}
				sc.out = sc.out[:0]
				if entry >= 0 {
					u := uint32(entry)
					if idx.isAlive(u) && idx.hasLabel(u, lid) && matchesAllExcept(idx, u, q.wheres, i, conn) {
						sc.out = append(sc.out, u)
					}
					return sc.out, nil
				}
				for _, u := range idx.dupNames[int(-entry-1)] {
					if idx.isAlive(u) && idx.hasLabel(u, lid) && matchesAllExcept(idx, u, q.wheres, i, conn) {
						sc.out = append(sc.out, u)
					}
				}
				return sc.out, nil
			}
		}
	}

	candidates := idx.labelToNodes[lid]
	if len(candidates) == 0 {
		return nil, nil
	}
	sc.out = sc.out[:0]
	if len(q.wheres) == 0 && !idx.hasDeleted {
		sc.out = append(sc.out, candidates...)
		return sc.out, nil
	}
	for _, u := range candidates {
		if idx.hasDeleted && !idx.isAlive(u) {
			continue
		}
		if matchesAll(idx, u, q.wheres, conn) {
			sc.out = append(sc.out, u)
		}
	}
	return sc.out, nil
}

func evalStep(idx *memIndex, start []uint32, r relStep, sc *bfsScratch, conn *sqlite.Conn) ([]uint32, error) {
	adj := idx.edgeTypes[r.edgeType]
	if adj == nil {
		return nil, nil
	}
	hasDeleted := idx.hasDeleted
	alive := idx.alive

	// Ultra-fast 1-hop single-start path for small degree: avoids bitset work.
	if r.maxHops == 1 && len(start) == 1 && r.direction != Both && adj.addOut == nil {
		u := start[0]
		if int(u) < adj.csrNodes {
			var nbrs []uint32
			if r.direction == Outgoing {
				nbrs = adj.outDst[adj.outOff[u]:adj.outOff[u+1]]
			} else {
				nbrs = adj.inSrc[adj.inOff[u]:adj.inOff[u+1]]
			}
			if len(nbrs) <= 16 {
				sc.out = sc.out[:0]
				for _, v := range nbrs {
					if hasDeleted && (alive[v>>6]&(1<<(v&63))) == 0 {
						continue
					}
					if !slices.Contains(sc.out, v) && (len(r.wheres) == 0 || matchesAll(idx, v, r.wheres, conn)) {
						sc.out = append(sc.out, v)
					}
				}
				if len(sc.out) > 1 {
					slices.Sort(sc.out)
				}
				return sc.out, nil
			}
		}
	}

	words := (idx.numNodes() + 63) >> 6
	sc.cur = append(sc.cur[:0], start...)
	sc.reached = growWords(sc.reached, words)
	reached := sc.reached
	sc.reachWords = sc.reachWords[:0]

	if r.minHops == 1 {
		sc.expanded = growWords(sc.expanded, words)
		expanded := sc.expanded
		sc.expWords = sc.expWords[:0]
		for _, u := range sc.cur {
			w, mask := u>>6, uint64(1)<<(u&63)
			if expanded[w] == 0 {
				sc.expWords = append(sc.expWords, w)
			}
			expanded[w] |= mask
		}

		visit := func(v uint32, lastHop bool) {
			if hasDeleted && (alive[v>>6]&(1<<(v&63))) == 0 {
				return
			}
			w, mask := v>>6, uint64(1)<<(v&63)
			if reached[w] == 0 {
				sc.reachWords = append(sc.reachWords, w)
			}
			reached[w] |= mask
			if !lastHop && (expanded[w]&mask) == 0 {
				if expanded[w] == 0 {
					sc.expWords = append(sc.expWords, w)
				}
				expanded[w] |= mask
				sc.next = append(sc.next, v)
			}
		}

		for depth := 1; depth <= r.maxHops; depth++ {
			lastHop := depth == r.maxHops
			sc.next = sc.next[:0]
			for _, u := range sc.cur {
				if r.direction != Incoming {
					if int(u) < adj.csrNodes {
						for _, v := range adj.outDst[adj.outOff[u]:adj.outOff[u+1]] {
							visit(v, lastHop)
						}
					}
					if adj.addOut != nil {
						for _, v := range adj.addOut[u] {
							visit(v, lastHop)
						}
					}
				}
				if r.direction != Outgoing {
					if int(u) < adj.csrNodes {
						for _, v := range adj.inSrc[adj.inOff[u]:adj.inOff[u+1]] {
							visit(v, lastHop)
						}
					}
					if adj.addIn != nil {
						for _, v := range adj.addIn[u] {
							visit(v, lastHop)
						}
					}
				}
			}
			if len(sc.next) == 0 {
				break
			}
			sc.cur, sc.next = sc.next, sc.cur
		}

		for _, w := range sc.expWords {
			expanded[w] = 0
		}
	} else {
		sc.nextSeen = growWords(sc.nextSeen, words)
		nextSeen := sc.nextSeen

		visit := func(v uint32, record, lastHop bool) {
			if hasDeleted && (alive[v>>6]&(1<<(v&63))) == 0 {
				return
			}
			w, mask := v>>6, uint64(1)<<(v&63)
			if record {
				if reached[w] == 0 {
					sc.reachWords = append(sc.reachWords, w)
				}
				reached[w] |= mask
			}
			if !lastHop && (nextSeen[w]&mask) == 0 {
				nextSeen[w] |= mask
				sc.next = append(sc.next, v)
			}
		}

		for depth := 1; depth <= r.maxHops; depth++ {
			record := depth >= r.minHops
			lastHop := depth == r.maxHops
			sc.next = sc.next[:0]
			for _, u := range sc.cur {
				if r.direction != Incoming {
					if int(u) < adj.csrNodes {
						for _, v := range adj.outDst[adj.outOff[u]:adj.outOff[u+1]] {
							visit(v, record, lastHop)
						}
					}
					if adj.addOut != nil {
						for _, v := range adj.addOut[u] {
							visit(v, record, lastHop)
						}
					}
				}
				if r.direction != Outgoing {
					if int(u) < adj.csrNodes {
						for _, v := range adj.inSrc[adj.inOff[u]:adj.inOff[u+1]] {
							visit(v, record, lastHop)
						}
					}
					if adj.addIn != nil {
						for _, v := range adj.addIn[u] {
							visit(v, record, lastHop)
						}
					}
				}
			}
			if len(sc.next) == 0 {
				break
			}
			for _, v := range sc.next {
				nextSeen[v>>6] = 0
			}
			sc.cur, sc.next = sc.next, sc.cur
		}
	}

	// Extract reached slots in ascending order and zero touched words.
	sc.out = sc.out[:0]
	if len(sc.reachWords) <= words>>2 {
		if len(sc.reachWords) > 1 {
			slices.Sort(sc.reachWords)
		}
		for _, wi := range sc.reachWords {
			word := reached[wi]
			reached[wi] = 0
			base := wi << 6
			for word != 0 {
				u := base + uint32(bits.TrailingZeros64(word))
				word &= word - 1
				if len(r.wheres) == 0 || matchesAll(idx, u, r.wheres, conn) {
					sc.out = append(sc.out, u)
				}
			}
		}
	} else {
		for wi, word := range reached[:words] {
			if word == 0 {
				continue
			}
			reached[wi] = 0
			base := uint32(wi) << 6
			for word != 0 {
				u := base + uint32(bits.TrailingZeros64(word))
				word &= word - 1
				if len(r.wheres) == 0 || matchesAll(idx, u, r.wheres, conn) {
					sc.out = append(sc.out, u)
				}
			}
		}
	}
	return sc.out, nil
}

func buildResult(idx *memIndex, slots []uint32, q *Query, conn *sqlite.Conn) (*Result, error) {
	if q.offsetVal > 0 {
		if q.offsetVal >= len(slots) {
			return &Result{index: -1}, nil
		}
		slots = slots[q.offsetVal:]
	}
	if q.limitVal > 0 && q.limitVal < len(slots) {
		slots = slots[:q.limitVal]
	}
	if len(slots) == 0 {
		return &Result{index: -1}, nil
	}

	var wantName, wantLabels, wantCreated, wantUpdated, wantAllProps bool
	var propPaths []string
	if len(q.returnCols) == 0 {
		wantName = true
		wantCreated = true
		wantUpdated = true
		wantAllProps = true
		wantLabels = q.withLabels
	} else {
		hasProps := slices.Contains(q.returnCols, "properties")
		for _, col := range q.returnCols {
			switch col {
			case "id":
			case "name":
				wantName = true
			case "labels":
				wantLabels = true
			case "created_at":
				wantCreated = true
			case "updated_at":
				wantUpdated = true
			case "properties":
				wantAllProps = true
			default:
				if !hasProps && !slices.Contains(propPaths, col) {
					propPaths = append(propPaths, col)
				}
			}
		}
		if q.withLabels {
			wantLabels = true
		}
	}

	nodes := make([]Node, len(slots))
	rows := make([]ResultRow, len(slots))
	needProps := wantAllProps || len(propPaths) > 0
	var propSpecs []propPathSpec
	if len(propPaths) > 0 {
		propSpecs = makePropSpecs(propPaths)
	}

	var propStmt *sqlite.Stmt
	if needProps && !idx.propsCached {
		var err error
		propStmt, err = conn.Prepare("SELECT properties FROM nodes WHERE id = ?;")
		if err != nil {
			return nil, fmt.Errorf("graph: query properties: %w", err)
		}
	}

	for i, u := range slots {
		n := &nodes[i]
		n.ID = idx.slotToID[u]
		if wantName {
			n.Name = idx.nodeName(u)
		}
		if wantCreated {
			n.CreatedAt = idx.nodeCreatedAt(u)
		}
		if wantUpdated {
			n.UpdatedAt = idx.nodeUpdatedAt(u)
		}
		if wantLabels {
			n.Labels = idx.nodeLabelStrings(u)
		}
		if needProps {
			var raw string
			if idx.propsCached {
				raw = idx.nodeRawProps(u)
			} else {
				var err error
				raw, err = loadRawProps(propStmt, n.ID)
				if err != nil {
					return nil, err
				}
			}
			if wantAllProps {
				props, err := UnmarshalProperties(raw)
				if err != nil {
					return nil, fmt.Errorf("graph: query execution: %w", err)
				}
				n.Properties = props
			} else {
				m := make(map[string]any, len(propSpecs))
				extractJSONPaths(raw, propSpecs, m)
				n.Properties = m
			}
		}
		rows[i].Node = n
	}

	return &Result{rows: rows, index: -1}, nil
}

func loadRawProps(stmt *sqlite.Stmt, id int64) (string, error) {
	stmt.BindInt64(1, id)
	hasRow, err := stmt.Step()
	var raw string
	if err == nil && hasRow {
		raw = stmt.ColumnText(0)
	}
	resetErr := stmt.Reset()
	if err != nil {
		return "", fmt.Errorf("graph: load properties: %w", err)
	}
	if resetErr != nil {
		return "", fmt.Errorf("graph: load properties: %w", resetErr)
	}
	return raw, nil
}

func matchesAll(idx *memIndex, u uint32, wheres []whereClause, conn *sqlite.Conn) bool {
	for i := range wheres {
		if !evalWhere(idx, u, &wheres[i], conn) {
			return false
		}
	}
	return true
}

func matchesAllExcept(idx *memIndex, u uint32, wheres []whereClause, skip int, conn *sqlite.Conn) bool {
	for i := range wheres {
		if i == skip {
			continue
		}
		if !evalWhere(idx, u, &wheres[i], conn) {
			return false
		}
	}
	return true
}

func evalWhere(idx *memIndex, u uint32, w *whereClause, conn *sqlite.Conn) bool {
	var tok jsonToken

	if !w.isJSON {
		switch w.field {
		case "id":
			tok = jsonToken{kind: tokNumber, num: float64(idx.slotToID[u])}
		case "name":
			tok = jsonToken{kind: tokString, str: idx.nodeName(u)}
		case "created_at":
			tok = jsonToken{kind: tokString, str: idx.nodeCreatedAt(u)}
		case "updated_at":
			tok = jsonToken{kind: tokString, str: idx.nodeUpdatedAt(u)}
		case "properties":
			raw := idx.rawPropsForFilter(u, conn)
			if raw == "" {
				raw = "{}"
			}
			tok = jsonToken{kind: tokString, str: raw}
		default:
			return false
		}
	} else {
		raw := idx.rawPropsForFilter(u, conn)
		tok = extractJSONToken(raw, w.field)
		if tok.kind == tokMissing || tok.kind == tokNull {
			if w.op == "IS" {
				return w.value == nil
			}
			if w.op == "IS NOT" {
				return w.value != nil
			}
			return false
		}
	}

	if w.op == "IN" || w.op == "NOT IN" {
		matched := matchInToken(tok, w)
		if w.op == "NOT IN" {
			return !matched
		}
		return matched
	}
	if w.op == "IS" {
		return w.value != nil && compareToken(tok, w.value, w.castKind) == 0
	}
	if w.op == "IS NOT" {
		return w.value == nil || compareToken(tok, w.value, w.castKind) != 0
	}
	if w.value == nil {
		return false
	}
	if w.op == "LIKE" || w.op == "NOT LIKE" {
		matched := sqlLike(tokenToString(tok), valueToString(w.value))
		if w.op == "NOT LIKE" {
			return !matched
		}
		return matched
	}

	cmp := compareToken(tok, w.value, w.castKind)
	switch w.op {
	case "=":
		return cmp == 0
	case "!=", "<>":
		return cmp != 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	}
	return false
}

func matchInToken(tok jsonToken, w *whereClause) bool {
	for _, elem := range w.inValues {
		if elem != nil && compareToken(tok, elem, w.castKind) == 0 {
			return true
		}
	}
	return false
}

func compareToken(tok jsonToken, rhs any, mode castMode) int {
	switch mode {
	case castInt:
		a, b := tokenToInt(tok), toSQLInt(rhs)
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	case castFloat:
		a, b := tokenToFloat(tok), toSQLFloat(rhs)
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	}

	if tok.kind == tokNumber {
		if bf, ok := asFloat(rhs); ok {
			if tok.num < bf {
				return -1
			}
			if tok.num > bf {
				return 1
			}
			return 0
		}
	}
	if tok.kind == tokString {
		if s, ok := rhs.(string); ok {
			return strings.Compare(tok.str, s)
		}
	}
	if tok.kind == tokBool {
		if bb, ok := rhs.(bool); ok {
			if tok.b == bb {
				return 0
			}
			if !tok.b {
				return -1
			}
			return 1
		}
	}
	return strings.Compare(tokenToString(tok), valueToString(rhs))
}

func tokenToInt(tok jsonToken) int64 {
	switch tok.kind {
	case tokNumber:
		return int64(tok.num)
	case tokBool:
		if tok.b {
			return 1
		}
		return 0
	case tokString:
		n, _ := strconv.ParseInt(strings.TrimSpace(tok.str), 10, 64)
		return n
	}
	return 0
}

func tokenToFloat(tok jsonToken) float64 {
	switch tok.kind {
	case tokNumber:
		return tok.num
	case tokBool:
		if tok.b {
			return 1
		}
		return 0
	case tokString:
		f, _ := strconv.ParseFloat(strings.TrimSpace(tok.str), 64)
		return f
	}
	return 0
}

func tokenToString(tok jsonToken) string {
	switch tok.kind {
	case tokString, tokOther:
		return tok.str
	case tokNumber:
		return strconv.FormatFloat(tok.num, 'g', -1, 64)
	case tokBool:
		if tok.b {
			return "1"
		}
		return "0"
	}
	return ""
}

func (idx *memIndex) rawPropsForFilter(u uint32, conn *sqlite.Conn) string {
	if idx.propsCached {
		return idx.nodeRawProps(u)
	}
	if conn == nil {
		return ""
	}
	stmt, err := conn.Prepare("SELECT properties FROM nodes WHERE id = ?;")
	if err != nil {
		return ""
	}
	raw, _ := loadRawProps(stmt, idx.slotToID[u])
	return raw
}

type castMode uint8

const (
	castAuto castMode = iota
	castInt
	castFloat
)

func castModeFor(v any) castMode {
	switch v.(type) {
	case int, int8, int16, int32, int64:
		return castInt
	case float32, float64:
		return castFloat
	default:
		return castAuto
	}
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case int16:
		return float64(x), true
	case int8:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint64:
		return float64(x), true
	case uint32:
		return float64(x), true
	default:
		return 0, false
	}
}

func toSQLInt(v any) int64 {
	if n, ok := toInt64(v); ok {
		return n
	}
	switch x := v.(type) {
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	}
	return 0
}

func toSQLFloat(v any) float64 {
	if f, ok := asFloat(v); ok {
		return f
	}
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	}
	return 0
}

func valueToString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if x {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(v)
	}
}

// sqlLike matches SQLite LIKE semantics: '%' matches any sequence, '_' matches
// any single rune, and ASCII letters match case-insensitively.
func sqlLike(s, pattern string) bool {
	sr := []rune(s)
	pr := []rune(pattern)
	si, pi := 0, 0
	starP, starS := -1, 0

	for si < len(sr) {
		if pi < len(pr) && (pr[pi] == '_' || foldASCII(pr[pi]) == foldASCII(sr[si])) {
			si++
			pi++
		} else if pi < len(pr) && pr[pi] == '%' {
			starP = pi
			starS = si
			pi++
		} else if starP != -1 {
			pi = starP + 1
			starS++
			si = starS
		} else {
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '%' {
		pi++
	}
	return pi == len(pr)
}

func foldASCII(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + ('a' - 'A')
	}
	return r
}
