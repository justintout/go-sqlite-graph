package graph

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"zombiezen.com/go/sqlite"
)

// Node represents a graph node with labels and properties.
type Node struct {
	ID         int64
	Name       string
	Labels     []string
	CreatedAt  string
	UpdatedAt  string
	Properties map[string]any
}

// CreateNode inserts a new node into the graph.
func (g *Graph) CreateNode(ctx context.Context, n *Node) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	rawProps, err := createNodeInternal(conn, n)
	g.put(conn)
	if err != nil {
		return err
	}
	if g.hasIndex() {
		g.applyIndexOp(indexOp{
			kind:      opAddNode,
			id:        n.ID,
			name:      n.Name,
			createdAt: n.CreatedAt,
			updatedAt: n.UpdatedAt,
			rawProps:  rawProps,
			labels:    n.Labels,
		})
	}
	return nil
}

// GetNode retrieves a node by ID, including its labels.
func (g *Graph) GetNode(ctx context.Context, id int64) (*Node, error) {
	g.idxMu.RLock()
	if idx := g.idx; idx != nil && idx.propsCached {
		u, ok := idx.idToSlot(id)
		if !ok || !idx.isAlive(u) {
			g.idxMu.RUnlock()
			return nil, fmt.Errorf("graph: node %d not found", id)
		}
		n := &Node{
			ID:        id,
			Name:      idx.nodeName(u),
			Labels:    idx.nodeLabelStrings(u),
			CreatedAt: idx.nodeCreatedAt(u),
			UpdatedAt: idx.nodeUpdatedAt(u),
		}
		raw := idx.nodeRawProps(u)
		g.idxMu.RUnlock()
		var err error
		n.Properties, err = UnmarshalProperties(raw)
		if err != nil {
			return nil, fmt.Errorf("graph: get node: %w", err)
		}
		return n, nil
	}
	g.idxMu.RUnlock()

	conn, err := g.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer g.put(conn)
	return getNodeInternal(conn, id)
}

// UpdateNode updates a node's name and/or properties. Sets updated_at.
func (g *Graph) UpdateNode(ctx context.Context, n *Node) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	rawProps, err := updateNodeInternal(conn, n)
	g.put(conn)
	if err != nil {
		return err
	}
	if g.hasIndex() {
		g.applyIndexOp(indexOp{
			kind:      opUpdateNode,
			id:        n.ID,
			name:      n.Name,
			updatedAt: n.UpdatedAt,
			rawProps:  rawProps,
			labels:    n.Labels,
		})
	}
	return nil
}

// DeleteNode removes a node and (via CASCADE) its labels and connected edges.
func (g *Graph) DeleteNode(ctx context.Context, id int64) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	err = deleteNodeInternal(conn, id)
	g.put(conn)
	if err != nil {
		return err
	}
	if g.hasIndex() {
		g.applyIndexOp(indexOp{kind: opDeleteNode, id: id})
	}
	return nil
}

// AddLabels adds labels to an existing node (idempotent).
func (g *Graph) AddLabels(ctx context.Context, nodeID int64, labels ...string) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	err = addLabelsInternal(conn, nodeID, labels)
	g.put(conn)
	if err != nil {
		return err
	}
	if g.hasIndex() {
		g.applyIndexOp(indexOp{kind: opAddLabels, id: nodeID, labels: labels})
	}
	return nil
}

// RemoveLabels removes labels from a node.
func (g *Graph) RemoveLabels(ctx context.Context, nodeID int64, labels ...string) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	err = removeLabelsInternal(conn, nodeID, labels)
	g.put(conn)
	if err != nil {
		return err
	}
	if g.hasIndex() {
		g.applyIndexOp(indexOp{kind: opRemoveLabels, id: nodeID, labels: labels})
	}
	return nil
}

type cachedTS struct {
	ms  int64
	str string
}

var lastTS atomic.Pointer[cachedTS]

// timestamp returns the current time in the format of the schema's
// strftime('%Y-%m-%dT%H:%M:%fZ', 'now') column defaults. Cached per
// millisecond so bulk writes do not re-format and allocate on every row.
func timestamp() string {
	ms := time.Now().UnixMilli()
	if c := lastTS.Load(); c != nil && c.ms == ms {
		return c.str
	}
	s := time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	lastTS.Store(&cachedTS{ms: ms, str: s})
	return s
}

// beginAutoTx starts a top-level IMMEDIATE transaction when conn is in
// autocommit mode, using cached prepared statements instead of SAVEPOINT
// sub-journals. Inside a caller transaction it does nothing.
func beginAutoTx(conn *sqlite.Conn) (started bool, err error) {
	if !conn.AutocommitEnabled() {
		return false, nil
	}
	stmt, err := conn.Prepare("BEGIN IMMEDIATE;")
	if err != nil {
		return false, err
	}
	if err := stepAndReset(stmt); err != nil {
		return false, err
	}
	return true, nil
}

func finishAutoTx(conn *sqlite.Conn, started bool, errp *error) {
	if !started {
		return
	}
	if *errp == nil {
		stmt, err := conn.Prepare("COMMIT;")
		if err != nil {
			*errp = err
			return
		}
		if err := stepAndReset(stmt); err != nil {
			*errp = err
			return
		}
		return
	}
	if stmt, err := conn.Prepare("ROLLBACK;"); err == nil {
		_ = stepAndReset(stmt)
	}
}

const (
	sqlInsertNode  = "INSERT INTO nodes (name, properties, created_at, updated_at) VALUES (?, ?, ?, ?);"
	sqlInsertLabel = "INSERT OR IGNORE INTO node_labels (node_id, label) VALUES (?, ?);"
	sqlPutLabel    = "INSERT INTO node_labels (node_id, label) VALUES (?, ?);"
	sqlSelectNode  = "SELECT name, created_at, updated_at, properties FROM nodes WHERE id = ?;"
	sqlSelectLabel = "SELECT label FROM node_labels WHERE node_id = ? ORDER BY label;"
	sqlUpdateNode  = "UPDATE nodes SET name = ?, properties = ?, updated_at = ? WHERE id = ?;"
	sqlDeleteLbls  = "DELETE FROM node_labels WHERE node_id = ?;"
	sqlDeleteNode  = "DELETE FROM nodes WHERE id = ?;"
	sqlRemoveLabel = "DELETE FROM node_labels WHERE node_id = ? AND label = ?;"
)

func stepAndReset(stmt *sqlite.Stmt) error {
	_, err := stmt.Step()
	resetErr := stmt.Reset()
	if err != nil {
		return err
	}
	return resetErr
}

func createNodeInternal(conn *sqlite.Conn, n *Node) (rawProps string, err error) {
	props, err := MarshalProperties(n.Properties)
	if err != nil {
		return "", fmt.Errorf("graph: marshal properties: %w", err)
	}

	if len(n.Labels) > 0 {
		started, txErr := beginAutoTx(conn)
		if txErr != nil {
			return "", fmt.Errorf("graph: begin tx: %w", txErr)
		}
		defer finishAutoTx(conn, started, &err)
	}

	now := timestamp()
	stmt, err := conn.Prepare(sqlInsertNode)
	if err != nil {
		return "", fmt.Errorf("graph: insert node: %w", err)
	}
	stmt.BindText(1, n.Name)
	stmt.BindText(2, props)
	stmt.BindText(3, now)
	stmt.BindText(4, now)
	if err := stepAndReset(stmt); err != nil {
		return "", fmt.Errorf("graph: insert node: %w", err)
	}
	n.ID = conn.LastInsertRowID()
	n.CreatedAt, n.UpdatedAt = now, now

	if len(n.Labels) > 0 {
		lstmt, err := conn.Prepare(sqlInsertLabel)
		if err != nil {
			return "", fmt.Errorf("graph: insert label: %w", err)
		}
		for _, label := range n.Labels {
			lstmt.BindInt64(1, n.ID)
			lstmt.BindText(2, label)
			if err := stepAndReset(lstmt); err != nil {
				return "", fmt.Errorf("graph: insert label %q: %w", label, err)
			}
		}
	}

	return props, nil
}

func getNodeInternal(conn *sqlite.Conn, id int64) (*Node, error) {
	stmt, err := conn.Prepare(sqlSelectNode)
	if err != nil {
		return nil, fmt.Errorf("graph: get node: %w", err)
	}
	stmt.BindInt64(1, id)
	hasRow, err := stmt.Step()
	if err != nil {
		stmt.Reset()
		return nil, fmt.Errorf("graph: get node: %w", err)
	}
	if !hasRow {
		stmt.Reset()
		return nil, fmt.Errorf("graph: node %d not found", id)
	}
	n := &Node{
		ID:        id,
		Name:      stmt.ColumnText(0),
		CreatedAt: stmt.ColumnText(1),
		UpdatedAt: stmt.ColumnText(2),
	}
	rawProps := stmt.ColumnText(3)
	if err := stmt.Reset(); err != nil {
		return nil, fmt.Errorf("graph: get node: %w", err)
	}
	n.Properties, err = UnmarshalProperties(rawProps)
	if err != nil {
		return nil, fmt.Errorf("graph: get node: %w", err)
	}

	lstmt, err := conn.Prepare(sqlSelectLabel)
	if err != nil {
		return nil, fmt.Errorf("graph: get labels: %w", err)
	}
	lstmt.BindInt64(1, id)
	for {
		hasRow, err := lstmt.Step()
		if err != nil {
			lstmt.Reset()
			return nil, fmt.Errorf("graph: get labels: %w", err)
		}
		if !hasRow {
			break
		}
		n.Labels = append(n.Labels, lstmt.ColumnText(0))
	}
	if err := lstmt.Reset(); err != nil {
		return nil, fmt.Errorf("graph: get labels: %w", err)
	}

	return n, nil
}

func updateNodeInternal(conn *sqlite.Conn, n *Node) (rawProps string, err error) {
	props, err := MarshalProperties(n.Properties)
	if err != nil {
		return "", fmt.Errorf("graph: marshal properties: %w", err)
	}

	started, txErr := beginAutoTx(conn)
	if txErr != nil {
		return "", fmt.Errorf("graph: begin tx: %w", txErr)
	}
	defer finishAutoTx(conn, started, &err)

	now := timestamp()
	stmt, err := conn.Prepare(sqlUpdateNode)
	if err != nil {
		return "", fmt.Errorf("graph: update node: %w", err)
	}
	stmt.BindText(1, n.Name)
	stmt.BindText(2, props)
	stmt.BindText(3, now)
	stmt.BindInt64(4, n.ID)
	if err := stepAndReset(stmt); err != nil {
		return "", fmt.Errorf("graph: update node: %w", err)
	}
	if conn.Changes() == 0 {
		return "", fmt.Errorf("graph: node %d not found", n.ID)
	}
	n.UpdatedAt = now

	dstmt, err := conn.Prepare(sqlDeleteLbls)
	if err != nil {
		return "", fmt.Errorf("graph: delete labels: %w", err)
	}
	dstmt.BindInt64(1, n.ID)
	if err := stepAndReset(dstmt); err != nil {
		return "", fmt.Errorf("graph: delete labels: %w", err)
	}

	if len(n.Labels) > 0 {
		lstmt, err := conn.Prepare(sqlPutLabel)
		if err != nil {
			return "", fmt.Errorf("graph: insert label: %w", err)
		}
		for _, label := range n.Labels {
			lstmt.BindInt64(1, n.ID)
			lstmt.BindText(2, label)
			if err := stepAndReset(lstmt); err != nil {
				return "", fmt.Errorf("graph: insert label %q: %w", label, err)
			}
		}
	}

	return props, nil
}

func deleteNodeInternal(conn *sqlite.Conn, id int64) error {
	stmt, err := conn.Prepare(sqlDeleteNode)
	if err != nil {
		return fmt.Errorf("graph: delete node: %w", err)
	}
	stmt.BindInt64(1, id)
	if err := stepAndReset(stmt); err != nil {
		return fmt.Errorf("graph: delete node: %w", err)
	}
	if conn.Changes() == 0 {
		return fmt.Errorf("graph: node %d not found", id)
	}
	return nil
}

func addLabelsInternal(conn *sqlite.Conn, nodeID int64, labels []string) (err error) {
	if len(labels) == 0 {
		return nil
	}
	if len(labels) > 1 {
		started, txErr := beginAutoTx(conn)
		if txErr != nil {
			return fmt.Errorf("graph: begin tx: %w", txErr)
		}
		defer finishAutoTx(conn, started, &err)
	}
	stmt, err := conn.Prepare(sqlInsertLabel)
	if err != nil {
		return fmt.Errorf("graph: add label: %w", err)
	}
	for _, label := range labels {
		stmt.BindInt64(1, nodeID)
		stmt.BindText(2, label)
		if err := stepAndReset(stmt); err != nil {
			return fmt.Errorf("graph: add label %q: %w", label, err)
		}
	}
	return nil
}

func removeLabelsInternal(conn *sqlite.Conn, nodeID int64, labels []string) (err error) {
	if len(labels) == 0 {
		return nil
	}
	if len(labels) > 1 {
		started, txErr := beginAutoTx(conn)
		if txErr != nil {
			return fmt.Errorf("graph: begin tx: %w", txErr)
		}
		defer finishAutoTx(conn, started, &err)
	}
	stmt, err := conn.Prepare(sqlRemoveLabel)
	if err != nil {
		return fmt.Errorf("graph: remove label: %w", err)
	}
	for _, label := range labels {
		stmt.BindInt64(1, nodeID)
		stmt.BindText(2, label)
		if err := stepAndReset(stmt); err != nil {
			return fmt.Errorf("graph: remove label %q: %w", label, err)
		}
	}
	return nil
}
