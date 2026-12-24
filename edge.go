package graph

import (
	"context"
	"fmt"

	"zombiezen.com/go/sqlite"
)

// Edge represents a directed, typed relationship between two nodes.
type Edge struct {
	ID         int64
	SourceID   int64
	TargetID   int64
	Type       string
	Name       string
	CreatedAt  string
	UpdatedAt  string
	Properties map[string]any
}

// CreateEdge inserts a new edge between two nodes.
func (g *Graph) CreateEdge(ctx context.Context, e *Edge) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	err = createEdgeInternal(conn, e)
	g.put(conn)
	if err != nil {
		return err
	}
	if g.hasIndex() {
		g.applyIndexOp(indexOp{
			kind:     opAddEdge,
			srcID:    e.SourceID,
			dstID:    e.TargetID,
			edgeType: e.Type,
		})
	}
	return nil
}

// GetEdge retrieves an edge by ID.
func (g *Graph) GetEdge(ctx context.Context, id int64) (*Edge, error) {
	conn, err := g.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer g.put(conn)
	return getEdgeInternal(conn, id)
}

// UpdateEdge updates an edge's type, name, and/or properties.
func (g *Graph) UpdateEdge(ctx context.Context, e *Edge) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	needMeta := g.hasIndex()
	var srcID, dstID int64
	var oldType string
	var hasMeta bool
	if needMeta {
		srcID, dstID, oldType, hasMeta = edgeTopology(conn, e.ID)
	}
	err = updateEdgeInternal(conn, e)
	g.put(conn)
	if err != nil {
		return err
	}
	if hasMeta && oldType != e.Type {
		g.applyIndexOp(indexOp{
			kind:     opUpdateEdge,
			srcID:    srcID,
			dstID:    dstID,
			oldType:  oldType,
			edgeType: e.Type,
		})
	}
	return nil
}

// DeleteEdge removes an edge by ID.
func (g *Graph) DeleteEdge(ctx context.Context, id int64) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	var srcID, dstID int64
	var edgeType string
	var hasMeta bool
	if g.hasIndex() {
		srcID, dstID, edgeType, hasMeta = edgeTopology(conn, id)
	}
	err = deleteEdgeInternal(conn, id)
	g.put(conn)
	if err != nil {
		return err
	}
	if hasMeta {
		g.applyIndexOp(indexOp{
			kind:     opDeleteEdge,
			srcID:    srcID,
			dstID:    dstID,
			edgeType: edgeType,
		})
	}
	return nil
}

// EdgesBetween returns the edges whose source and target are both in nodeIDs,
// in no guaranteed order. With types given, it returns only edges of those
// types.
func (g *Graph) EdgesBetween(ctx context.Context, nodeIDs []int64, types ...string) ([]*Edge, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}

	// If the in-memory index is loaded, filter to only source IDs that actually
	// have a matching edge into nodeIDs before hitting SQLite.
	activeSources := nodeIDs
	g.idxMu.RLock()
	if idx := g.idx; idx != nil {
		activeSources = filterEdgeSources(idx, nodeIDs, types)
	}
	g.idxMu.RUnlock()
	if len(activeSources) == 0 {
		return nil, nil
	}

	conn, err := g.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer g.put(conn)
	return edgesBetweenSources(conn, activeSources, nodeIDs, types)
}

func filterEdgeSources(idx *memIndex, nodeIDs []int64, types []string) []int64 {
	slotSet := make(map[uint32]struct{}, len(nodeIDs))
	for _, id := range nodeIDs {
		if u, ok := idx.idToSlot(id); ok && idx.isAlive(u) {
			slotSet[u] = struct{}{}
		}
	}
	if len(slotSet) == 0 {
		return nil
	}

	var adjs []*edgeTypeAdj
	if len(types) > 0 {
		for _, t := range types {
			if adj := idx.edgeTypes[t]; adj != nil {
				adjs = append(adjs, adj)
			}
		}
	} else {
		adjs = make([]*edgeTypeAdj, 0, len(idx.edgeTypes))
		for _, adj := range idx.edgeTypes {
			adjs = append(adjs, adj)
		}
	}
	if len(adjs) == 0 {
		return nil
	}

	var active []int64
	for u := range slotSet {
		found := false
		for _, adj := range adjs {
			if int(u) < adj.csrNodes {
				for _, v := range adj.outDst[adj.outOff[u]:adj.outOff[u+1]] {
					if _, ok := slotSet[v]; ok {
						found = true
						break
					}
				}
			}
			if !found && adj.addOut != nil {
				for _, v := range adj.addOut[u] {
					if _, ok := slotSet[v]; ok {
						found = true
						break
					}
				}
			}
			if found {
				break
			}
		}
		if found {
			active = append(active, idx.slotToID[u])
		}
	}
	return active
}

const (
	edgeCols      = "e.id, e.source_id, e.target_id, e.type, e.name, e.created_at, e.updated_at, e.properties"
	sqlInsertEdge = "INSERT INTO edges (source_id, target_id, type, name, properties, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?);"
	sqlSelectEdge = "SELECT " + edgeCols + " FROM edges e WHERE e.id = ?;"
	sqlEdgeTopo   = "SELECT source_id, target_id, type FROM edges WHERE id = ?;"
	sqlEdgesBySrc = "SELECT " + edgeCols + " FROM edges e WHERE e.source_id = ?;"
	sqlUpdateEdge = "UPDATE edges SET type = ?, name = ?, properties = ?, updated_at = ? WHERE id = ?;"
	sqlDeleteEdge = "DELETE FROM edges WHERE id = ?;"
)

func edgeTopology(conn *sqlite.Conn, id int64) (srcID, dstID int64, edgeType string, ok bool) {
	stmt, err := conn.Prepare(sqlEdgeTopo)
	if err != nil {
		return 0, 0, "", false
	}
	stmt.BindInt64(1, id)
	hasRow, err := stmt.Step()
	if err == nil && hasRow {
		srcID = stmt.ColumnInt64(0)
		dstID = stmt.ColumnInt64(1)
		edgeType = stmt.ColumnText(2)
		ok = true
	}
	stmt.Reset()
	return srcID, dstID, edgeType, ok
}

func createEdgeInternal(conn *sqlite.Conn, e *Edge) error {
	props, err := MarshalProperties(e.Properties)
	if err != nil {
		return fmt.Errorf("graph: marshal properties: %w", err)
	}

	now := timestamp()
	stmt, err := conn.Prepare(sqlInsertEdge)
	if err != nil {
		return fmt.Errorf("graph: insert edge: %w", err)
	}
	stmt.BindInt64(1, e.SourceID)
	stmt.BindInt64(2, e.TargetID)
	stmt.BindText(3, e.Type)
	stmt.BindText(4, e.Name)
	stmt.BindText(5, props)
	stmt.BindText(6, now)
	stmt.BindText(7, now)
	if err := stepAndReset(stmt); err != nil {
		return fmt.Errorf("graph: insert edge: %w", err)
	}
	e.ID = conn.LastInsertRowID()
	e.CreatedAt, e.UpdatedAt = now, now

	return nil
}

// scanEdge reads a row selected with edgeCols.
func scanEdge(stmt *sqlite.Stmt) (*Edge, error) {
	e := &Edge{
		ID:        stmt.ColumnInt64(0),
		SourceID:  stmt.ColumnInt64(1),
		TargetID:  stmt.ColumnInt64(2),
		Type:      stmt.ColumnText(3),
		Name:      stmt.ColumnText(4),
		CreatedAt: stmt.ColumnText(5),
		UpdatedAt: stmt.ColumnText(6),
	}
	var err error
	e.Properties, err = UnmarshalProperties(stmt.ColumnText(7))
	return e, err
}

func getEdgeInternal(conn *sqlite.Conn, id int64) (*Edge, error) {
	stmt, err := conn.Prepare(sqlSelectEdge)
	if err != nil {
		return nil, fmt.Errorf("graph: get edge: %w", err)
	}
	stmt.BindInt64(1, id)
	hasRow, err := stmt.Step()
	if err != nil {
		stmt.Reset()
		return nil, fmt.Errorf("graph: get edge: %w", err)
	}
	if !hasRow {
		stmt.Reset()
		return nil, fmt.Errorf("graph: edge %d not found", id)
	}
	e, err := scanEdge(stmt)
	resetErr := stmt.Reset()
	if err != nil {
		return nil, fmt.Errorf("graph: get edge: %w", err)
	}
	if resetErr != nil {
		return nil, fmt.Errorf("graph: get edge: %w", resetErr)
	}
	return e, nil
}

func edgesBetweenInternal(conn *sqlite.Conn, nodeIDs []int64, types []string) ([]*Edge, error) {
	return edgesBetweenSources(conn, nodeIDs, nodeIDs, types)
}

func edgesBetweenSources(conn *sqlite.Conn, sources, allIDs []int64, types []string) ([]*Edge, error) {
	if len(sources) == 0 || len(allIDs) == 0 {
		return nil, nil
	}
	idSet := make(map[int64]struct{}, len(allIDs))
	for _, id := range allIDs {
		idSet[id] = struct{}{}
	}
	srcSet := idSet
	if len(sources) != len(allIDs) {
		srcSet = make(map[int64]struct{}, len(sources))
		for _, id := range sources {
			srcSet[id] = struct{}{}
		}
	}
	var typeSet map[string]struct{}
	if len(types) > 0 {
		typeSet = make(map[string]struct{}, len(types))
		for _, t := range types {
			typeSet[t] = struct{}{}
		}
	}

	stmt, err := conn.Prepare(sqlEdgesBySrc)
	if err != nil {
		return nil, fmt.Errorf("graph: edges between: %w", err)
	}

	var edges []*Edge
	for srcID := range srcSet {
		stmt.BindInt64(1, srcID)
		for {
			hasRow, err := stmt.Step()
			if err != nil {
				stmt.Reset()
				return nil, fmt.Errorf("graph: edges between: %w", err)
			}
			if !hasRow {
				break
			}
			targetID := stmt.ColumnInt64(2)
			if _, ok := idSet[targetID]; !ok {
				continue
			}
			edgeType := stmt.ColumnText(3)
			if typeSet != nil {
				if _, ok := typeSet[edgeType]; !ok {
					continue
				}
			}
			e := &Edge{
				ID:        stmt.ColumnInt64(0),
				SourceID:  stmt.ColumnInt64(1),
				TargetID:  targetID,
				Type:      edgeType,
				Name:      stmt.ColumnText(4),
				CreatedAt: stmt.ColumnText(5),
				UpdatedAt: stmt.ColumnText(6),
			}
			e.Properties, err = UnmarshalProperties(stmt.ColumnText(7))
			if err != nil {
				stmt.Reset()
				return nil, fmt.Errorf("graph: edges between: %w", err)
			}
			edges = append(edges, e)
		}
		if err := stmt.Reset(); err != nil {
			return nil, fmt.Errorf("graph: edges between: %w", err)
		}
	}
	return edges, nil
}

func updateEdgeInternal(conn *sqlite.Conn, e *Edge) error {
	props, err := MarshalProperties(e.Properties)
	if err != nil {
		return fmt.Errorf("graph: marshal properties: %w", err)
	}

	now := timestamp()
	stmt, err := conn.Prepare(sqlUpdateEdge)
	if err != nil {
		return fmt.Errorf("graph: update edge: %w", err)
	}
	stmt.BindText(1, e.Type)
	stmt.BindText(2, e.Name)
	stmt.BindText(3, props)
	stmt.BindText(4, now)
	stmt.BindInt64(5, e.ID)
	if err := stepAndReset(stmt); err != nil {
		return fmt.Errorf("graph: update edge: %w", err)
	}
	if conn.Changes() == 0 {
		return fmt.Errorf("graph: edge %d not found", e.ID)
	}
	e.UpdatedAt = now

	return nil
}

func deleteEdgeInternal(conn *sqlite.Conn, id int64) error {
	stmt, err := conn.Prepare(sqlDeleteEdge)
	if err != nil {
		return fmt.Errorf("graph: delete edge: %w", err)
	}
	stmt.BindInt64(1, id)
	if err := stepAndReset(stmt); err != nil {
		return fmt.Errorf("graph: delete edge: %w", err)
	}
	if conn.Changes() == 0 {
		return fmt.Errorf("graph: edge %d not found", id)
	}
	return nil
}
