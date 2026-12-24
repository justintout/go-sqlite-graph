package graph

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"zombiezen.com/go/sqlite"
)

// Direction indicates edge traversal direction.
type Direction int

const (
	Outgoing Direction = iota // source -> target
	Incoming                  // target -> source
	Both                      // either direction
)

// MaxHops is the maximum allowed hop depth for traversal queries.
const MaxHops = 10

// validOps is the whitelist of allowed filter operators.
var validOps = map[string]bool{
	"=": true, "!=": true, "<>": true,
	">": true, "<": true, ">=": true, "<=": true,
	"LIKE": true, "NOT LIKE": true,
	"IN": true, "NOT IN": true,
	"IS": true, "IS NOT": true,
}

// filterCols is the whitelist of node columns Where and WhereRel accept.
var filterCols = map[string]bool{
	"id": true, "name": true, "created_at": true, "updated_at": true, "properties": true,
}

type whereClause struct {
	field    string // column name, or escaped gjson path when isJSON is true
	op       string
	value    any
	inValues []any
	isJSON   bool
	castKind castMode
}

// newWhere validates a filter on a column, or on a property path if isJSON.
func newWhere(field, op string, value any, isJSON bool) (whereClause, error) {
	if !isJSON && !filterCols[field] {
		return whereClause{}, fmt.Errorf("graph: invalid column %q; use WhereJSON for properties", field)
	}
	w := whereClause{field: field, op: strings.ToUpper(op), value: value, isJSON: isJSON}
	if isJSON {
		w.field = escapeGJSONPath(field)
	}
	if !validOps[w.op] {
		return whereClause{}, fmt.Errorf("graph: invalid operator %q", op)
	}
	if w.op != "IN" && w.op != "NOT IN" {
		if isJSON {
			w.castKind = castModeFor(value)
		}
		return w, nil
	}
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Slice || v.Type().Elem().Kind() == reflect.Uint8 {
		return whereClause{}, fmt.Errorf("graph: %s requires a slice value, got %T", w.op, value)
	}
	n := v.Len()
	w.inValues = make([]any, n)
	for i := range n {
		w.inValues[i] = v.Index(i).Interface()
	}
	if isJSON {
		w.castKind = castModeFor(reflect.Zero(v.Type().Elem()).Interface())
	}
	return w, nil
}

type relStep struct {
	edgeType  string
	direction Direction
	minHops   int
	maxHops   int
	wheres    []whereClause
}

// Query is a fluent builder for graph traversal queries.
type Query struct {
	g          *Graph
	tx         *Tx
	matchLabel string
	wheres     []whereClause
	rels       []relStep
	whereBuf   [2]whereClause
	relBuf     [2]relStep
	returnCols []string
	withLabels bool
	limitVal   int
	offsetVal  int
	err        error // captures builder errors
}

// Match starts a query by filtering nodes with the given label.
func (g *Graph) Match(label string) *Query {
	q := &Query{
		g:          g,
		matchLabel: label,
	}
	q.wheres = q.whereBuf[:0]
	q.rels = q.relBuf[:0]
	return q
}

// Where adds a column-level filter on the starting node set.
// IN and NOT IN take a slice value.
func (q *Query) Where(field, op string, value any) *Query {
	return q.where(field, op, value, false)
}

// WhereJSON adds a JSON property filter on the starting node set.
// IN and NOT IN take a slice value.
func (q *Query) WhereJSON(path, op string, value any) *Query {
	return q.where(path, op, value, true)
}

func (q *Query) where(field, op string, value any, isJSON bool) *Query {
	w, err := newWhere(field, op, value, isJSON)
	if err != nil {
		q.err = err
		return q
	}
	q.wheres = append(q.wheres, w)
	return q
}

// Related adds a relationship traversal step (outgoing direction).
func (q *Query) Related(edgeType string, minHops, maxHops int) *Query {
	return q.RelatedDir(edgeType, Outgoing, minHops, maxHops)
}

// RelatedDir adds a relationship traversal step with explicit direction.
func (q *Query) RelatedDir(edgeType string, dir Direction, minHops, maxHops int) *Query {
	if minHops < 1 {
		q.err = fmt.Errorf("graph: minHops must be >= 1, got %d", minHops)
		return q
	}
	if maxHops < minHops {
		q.err = fmt.Errorf("graph: maxHops (%d) must be >= minHops (%d)", maxHops, minHops)
		return q
	}
	if maxHops > MaxHops {
		q.err = fmt.Errorf("graph: maxHops (%d) exceeds limit of %d", maxHops, MaxHops)
		return q
	}
	q.rels = append(q.rels, relStep{
		edgeType:  edgeType,
		direction: dir,
		minHops:   minHops,
		maxHops:   maxHops,
	})
	return q
}

// BreadthFirst validates that the most recent Related() step starts at minHops
// of 1. The in-memory CSR engine always expands each node at most once for
// minHops == 1 traversals, so BreadthFirst is now automatic and retained for
// API compatibility.
func (q *Query) BreadthFirst() *Query {
	if len(q.rels) == 0 {
		q.err = fmt.Errorf("graph: BreadthFirst called without a preceding Related()")
		return q
	}
	r := &q.rels[len(q.rels)-1]
	if r.minHops != 1 {
		q.err = fmt.Errorf("graph: BreadthFirst requires minHops of 1, got %d", r.minHops)
		return q
	}
	return q
}

// WhereRel adds a column filter on nodes reached in the most recent Related() step.
func (q *Query) WhereRel(field, op string, value any) *Query {
	return q.whereRel(field, op, value, false)
}

// WhereRelJSON adds a JSON property filter on nodes reached in the most recent Related() step.
func (q *Query) WhereRelJSON(path, op string, value any) *Query {
	return q.whereRel(path, op, value, true)
}

func (q *Query) whereRel(field, op string, value any, isJSON bool) *Query {
	w, err := newWhere(field, op, value, isJSON)
	if err != nil {
		q.err = err
		return q
	}
	if len(q.rels) == 0 {
		q.err = fmt.Errorf("graph: WhereRel called without a preceding Related()")
		return q
	}
	idx := len(q.rels) - 1
	q.rels[idx].wheres = append(q.rels[idx].wheres, w)
	return q
}

// Return specifies which columns/properties to project in results.
// Known columns (name, labels, created_at, updated_at, properties) map to Node fields.
// Other names are treated as JSON property paths and set in Node.Properties
// under the name as given; paths missing from a node are omitted. Node.ID is
// always set. Fields not returned are left zero, and Properties is nil unless
// properties or a path is returned. Without Return, every field except Labels
// is returned.
func (q *Query) Return(cols ...string) *Query {
	for _, c := range cols {
		if c == "" {
			q.err = fmt.Errorf("graph: Return called with an empty column name")
			return q
		}
	}
	q.returnCols = cols
	return q
}

// WithLabels adds Node.Labels to the fields the query returns, whether those
// are the defaults or the columns named by Return.
func (q *Query) WithLabels() *Query {
	q.withLabels = true
	return q
}

// Limit sets a maximum number of results.
func (q *Query) Limit(n int) *Query {
	q.limitVal = n
	return q
}

// Offset sets a result offset for pagination.
func (q *Query) Offset(n int) *Query {
	q.offsetVal = n
	return q
}

func (q *Query) resolveIndex(ctx context.Context) (idx *memIndex, conn *sqlite.Conn, unlockIdx, putConn bool, err error) {
	if q.tx != nil && q.tx.wrote {
		idx, err = loadIndex(q.tx.conn)
		if err != nil {
			return nil, nil, false, false, err
		}
		return idx, q.tx.conn, false, false, nil
	}

	idx, err = q.g.acquireIndexRLock(ctx)
	if err != nil {
		return nil, nil, false, false, err
	}
	if idx.propsCached {
		return idx, nil, true, false, nil
	}

	if q.tx != nil {
		return idx, q.tx.conn, true, false, nil
	}
	conn, err = q.g.conn(ctx)
	if err != nil {
		q.g.idxMu.RUnlock()
		return nil, nil, false, false, err
	}
	return idx, conn, true, true, nil
}

// Run executes the query and returns results.
func (q *Query) Run(ctx context.Context) (*Result, error) {
	if q.err != nil {
		return nil, q.err
	}
	idx, conn, unlockIdx, putConn, err := q.resolveIndex(ctx)
	if err != nil {
		return nil, err
	}
	if putConn {
		defer q.g.put(conn)
	}
	if unlockIdx {
		defer q.g.idxMu.RUnlock()
	}
	return q.exec(idx, conn)
}

// Count executes the query and returns only the count of matching results.
func (q *Query) Count(ctx context.Context) (int64, error) {
	if q.err != nil {
		return 0, q.err
	}
	idx, conn, unlockIdx, putConn, err := q.resolveIndex(ctx)
	if err != nil {
		return 0, err
	}
	if putConn {
		defer q.g.put(conn)
	}
	if unlockIdx {
		defer q.g.idxMu.RUnlock()
	}
	return q.execCount(idx, conn)
}
