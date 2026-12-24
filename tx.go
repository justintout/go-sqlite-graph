package graph

import (
	"context"
	"fmt"
	"slices"

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

const maxTxBufferedOps = 4096

// Tx represents an explicit graph transaction.
//
// A method that returns an error may have applied part of its writes, such as
// a node without its labels. Roll back the transaction after any error.
type Tx struct {
	g         *Graph
	conn      *sqlite.Conn
	done      bool
	end       func(*error)
	wrote     bool
	bulkDirty bool
	ops       []indexOp
}

// BeginTx starts a new transaction and acquires a connection from the pool.
func (g *Graph) BeginTx(ctx context.Context) (*Tx, error) {
	conn, err := g.conn(ctx)
	if err != nil {
		return nil, err
	}

	end, err := sqlitex.ImmediateTransaction(conn)
	if err != nil {
		g.put(conn)
		return nil, fmt.Errorf("graph: begin tx: %w", err)
	}

	return &Tx{g: g, conn: conn, end: end}, nil
}

func (tx *Tx) record(op indexOp) {
	tx.wrote = true
	if tx.bulkDirty || !tx.g.hasIndex() {
		return
	}
	if len(tx.ops) >= maxTxBufferedOps {
		tx.ops = nil
		tx.bulkDirty = true
		return
	}
	if len(op.labels) > 0 {
		op.labels = slices.Clone(op.labels)
	}
	tx.ops = append(tx.ops, op)
}

// Commit commits the transaction and returns the connection to the pool.
func (tx *Tx) Commit() error {
	if tx.done {
		return fmt.Errorf("graph: transaction already finished")
	}
	tx.done = true
	var err error
	tx.end(&err)
	tx.g.put(tx.conn)
	if err != nil {
		return fmt.Errorf("graph: commit: %w", err)
	}

	if tx.wrote {
		tx.g.idxMu.Lock()
		if tx.g.idx != nil {
			if tx.bulkDirty {
				tx.g.idx = nil
			} else {
				for _, op := range tx.ops {
					tx.g.idx.applyOp(op)
				}
			}
		}
		tx.g.idxMu.Unlock()
	}
	tx.ops = nil
	return nil
}

// Rollback rolls back the transaction and returns the connection to the pool.
func (tx *Tx) Rollback() error {
	if tx.done {
		return nil // idempotent rollback for defer patterns
	}
	tx.done = true
	tx.ops = nil
	rollbackErr := fmt.Errorf("rollback")
	tx.end(&rollbackErr)
	tx.g.put(tx.conn)
	return nil
}

// CreateNode creates a node within this transaction.
func (tx *Tx) CreateNode(ctx context.Context, n *Node) error {
	rawProps, err := createNodeInternal(tx.conn, n)
	if err != nil {
		return err
	}
	tx.record(indexOp{
		kind:      opAddNode,
		id:        n.ID,
		name:      n.Name,
		createdAt: n.CreatedAt,
		updatedAt: n.UpdatedAt,
		rawProps:  rawProps,
		labels:    n.Labels,
	})
	return nil
}

// GetNode retrieves a node within this transaction.
func (tx *Tx) GetNode(ctx context.Context, id int64) (*Node, error) {
	return getNodeInternal(tx.conn, id)
}

// UpdateNode updates a node within this transaction.
func (tx *Tx) UpdateNode(ctx context.Context, n *Node) error {
	rawProps, err := updateNodeInternal(tx.conn, n)
	if err != nil {
		return err
	}
	tx.record(indexOp{
		kind:      opUpdateNode,
		id:        n.ID,
		name:      n.Name,
		updatedAt: n.UpdatedAt,
		rawProps:  rawProps,
		labels:    n.Labels,
	})
	return nil
}

// DeleteNode deletes a node within this transaction.
func (tx *Tx) DeleteNode(ctx context.Context, id int64) error {
	if err := deleteNodeInternal(tx.conn, id); err != nil {
		return err
	}
	tx.record(indexOp{kind: opDeleteNode, id: id})
	return nil
}

// AddLabels adds labels within this transaction.
func (tx *Tx) AddLabels(ctx context.Context, nodeID int64, labels ...string) error {
	if err := addLabelsInternal(tx.conn, nodeID, labels); err != nil {
		return err
	}
	tx.record(indexOp{kind: opAddLabels, id: nodeID, labels: labels})
	return nil
}

// RemoveLabels removes labels within this transaction.
func (tx *Tx) RemoveLabels(ctx context.Context, nodeID int64, labels ...string) error {
	if err := removeLabelsInternal(tx.conn, nodeID, labels); err != nil {
		return err
	}
	tx.record(indexOp{kind: opRemoveLabels, id: nodeID, labels: labels})
	return nil
}

// CreateEdge creates an edge within this transaction.
func (tx *Tx) CreateEdge(ctx context.Context, e *Edge) error {
	if err := createEdgeInternal(tx.conn, e); err != nil {
		return err
	}
	tx.record(indexOp{
		kind:     opAddEdge,
		srcID:    e.SourceID,
		dstID:    e.TargetID,
		edgeType: e.Type,
	})
	return nil
}

// GetEdge retrieves an edge within this transaction.
func (tx *Tx) GetEdge(ctx context.Context, id int64) (*Edge, error) {
	return getEdgeInternal(tx.conn, id)
}

// UpdateEdge updates an edge within this transaction.
func (tx *Tx) UpdateEdge(ctx context.Context, e *Edge) error {
	var srcID, dstID int64
	var oldType string
	var hasMeta bool
	if !tx.bulkDirty && tx.g.hasIndex() {
		srcID, dstID, oldType, hasMeta = edgeTopology(tx.conn, e.ID)
	}
	if err := updateEdgeInternal(tx.conn, e); err != nil {
		return err
	}
	if hasMeta && oldType != e.Type {
		tx.record(indexOp{
			kind:     opUpdateEdge,
			srcID:    srcID,
			dstID:    dstID,
			oldType:  oldType,
			edgeType: e.Type,
		})
	} else {
		tx.wrote = true
	}
	return nil
}

// DeleteEdge deletes an edge within this transaction.
func (tx *Tx) DeleteEdge(ctx context.Context, id int64) error {
	var srcID, dstID int64
	var edgeType string
	var hasMeta bool
	if !tx.bulkDirty && tx.g.hasIndex() {
		srcID, dstID, edgeType, hasMeta = edgeTopology(tx.conn, id)
	}
	if err := deleteEdgeInternal(tx.conn, id); err != nil {
		return err
	}
	if hasMeta {
		tx.record(indexOp{
			kind:     opDeleteEdge,
			srcID:    srcID,
			dstID:    dstID,
			edgeType: edgeType,
		})
	} else {
		tx.wrote = true
	}
	return nil
}

// EdgesBetween returns the edges between nodeIDs within this transaction.
func (tx *Tx) EdgesBetween(ctx context.Context, nodeIDs []int64, types ...string) ([]*Edge, error) {
	return edgesBetweenInternal(tx.conn, nodeIDs, types)
}

// Match starts a query within this transaction.
func (tx *Tx) Match(label string) *Query {
	q := &Query{
		g:          tx.g,
		tx:         tx,
		matchLabel: label,
	}
	q.wheres = q.whereBuf[:0]
	q.rels = q.relBuf[:0]
	return q
}
