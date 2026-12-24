package graph

import (
	"fmt"
	"slices"
	"strings"

	"zombiezen.com/go/sqlite"
)

// maxPropCacheBytes caps raw JSON property bytes kept in the in-memory arena.
// Graphs exceeding this fall back to loading properties from SQLite on demand.
const maxPropCacheBytes = 64 << 20

// maxDirectID caps the flat id->slot lookup table so sparse user-supplied IDs
// do not allocate huge slices; larger IDs spill into sparseID.
const maxDirectID = 4 << 20

// memIndex is an in-memory CSR/CSC topology and node metadata index backed by
// SQLite. Cold load builds contiguous, pointer-free arenas; incremental writes
// append O(1) deltas and compact automatically when needed.
type memIndex struct {
	slotToID   []int64
	directID   []uint32 // directID[id] = slot + 1 (0 means absent)
	sparseID   map[int64]uint32
	alive      []uint64
	hasDeleted bool

	// Packed arenas from cold load (slots 0..baseNodes-1).
	baseNodes     int
	nameArena     string
	nameOff       []uint32
	propArena     string
	propOff       []uint32
	propsCached   bool
	propBytes     int
	nodeLabelData []uint32
	nodeLabelOff  []uint32

	// Incremental node data added or modified after cold load.
	extraNames    []string
	overrideName  map[uint32]string
	extraProps    []string
	overrideProp  map[uint32]string
	extraLabels   [][]uint32
	overrideLabel map[uint32][]uint32

	// Deduplicated timestamps (most nodes in a batch share a timestamp).
	createdIdx []uint32
	updatedIdx []uint32
	tsTable    []string
	tsMap      map[string]uint32

	// Name lookup: >=0 is the single slot with that name; <0 indexes dupNames[-v-1].
	nameOne  map[string]int32
	dupNames [][]uint32

	// Interned labels and inverted index.
	labelNames   []string
	labelToID    map[string]uint32
	labelToNodes [][]uint32

	// Per-edge-type CSR (outgoing) and CSC (incoming).
	edgeTypes map[string]*edgeTypeAdj
}

type edgeTypeAdj struct {
	csrNodes int
	outOff   []uint32
	outDst   []uint32
	inOff    []uint32
	inSrc    []uint32

	addOut   map[uint32][]uint32
	addIn    map[uint32][]uint32
	delEdges map[uint64]int32
	deltaOps int
}

type indexOpKind uint8

const (
	opAddNode indexOpKind = iota
	opUpdateNode
	opDeleteNode
	opAddLabels
	opRemoveLabels
	opAddEdge
	opUpdateEdge
	opDeleteEdge
)

type indexOp struct {
	kind      indexOpKind
	id        int64
	srcID     int64
	dstID     int64
	name      string
	createdAt string
	updatedAt string
	rawProps  string
	labels    []string
	edgeType  string
	oldType   string
}

func loadIndex(conn *sqlite.Conn) (*memIndex, error) {
	idx := &memIndex{
		propsCached: true,
		tsMap:       make(map[string]uint32, 16),
		nameOne:     make(map[string]int32, 64),
		labelToID:   make(map[string]uint32, 8),
		edgeTypes:   make(map[string]*edgeTypeAdj, 8),
	}

	// 1. Load nodes sequentially into packed arenas.
	var nameBuf strings.Builder
	var propBuf strings.Builder
	idx.nameOff = append(idx.nameOff, 0)
	idx.propOff = append(idx.propOff, 0)

	stmt, err := conn.Prepare("SELECT id, name, created_at, updated_at, properties FROM nodes ORDER BY id;")
	if err != nil {
		return nil, fmt.Errorf("graph: load nodes: %w", err)
	}
	var maxID int64
	for {
		hasRow, err := stmt.Step()
		if err != nil {
			stmt.Reset()
			return nil, fmt.Errorf("graph: load nodes: %w", err)
		}
		if !hasRow {
			break
		}
		id := stmt.ColumnInt64(0)
		name := stmt.ColumnText(1)
		createdAt := stmt.ColumnText(2)
		updatedAt := stmt.ColumnText(3)
		rawProps := stmt.ColumnText(4)

		idx.slotToID = append(idx.slotToID, id)
		if id > maxID {
			maxID = id
		}

		nameBuf.WriteString(name)
		idx.nameOff = append(idx.nameOff, uint32(nameBuf.Len()))

		idx.createdIdx = append(idx.createdIdx, idx.internTS(createdAt))
		idx.updatedIdx = append(idx.updatedIdx, idx.internTS(updatedAt))

		if idx.propsCached {
			if rawProps != "" && rawProps != "{}" {
				if propBuf.Len()+len(rawProps) > maxPropCacheBytes {
					idx.dropPropsCache()
					propBuf.Reset()
				} else {
					propBuf.WriteString(rawProps)
				}
			}
			if idx.propsCached {
				idx.propOff = append(idx.propOff, uint32(propBuf.Len()))
			}
		}
	}
	if err := stmt.Reset(); err != nil {
		return nil, fmt.Errorf("graph: load nodes: %w", err)
	}

	n := len(idx.slotToID)
	idx.baseNodes = n
	idx.nameArena = nameBuf.String()
	if idx.propsCached {
		idx.propArena = propBuf.String()
		idx.propBytes = len(idx.propArena)
	}

	// Build alive bitset (all loaded nodes start alive).
	idx.alive = make([]uint64, (n+63)>>6)
	for i := range n {
		idx.alive[i>>6] |= 1 << (uint(i) & 63)
	}

	// Build id -> slot mapping and name index.
	directLimit := int(maxID)
	if directLimit > maxDirectID {
		directLimit = maxDirectID
	}
	if directLimit > 0 {
		idx.directID = make([]uint32, directLimit+1)
	}
	if n > 64 {
		idx.nameOne = make(map[string]int32, n)
	}
	for slot, id := range idx.slotToID {
		u := uint32(slot)
		idx.mapID(id, u)
		name := idx.nameArena[idx.nameOff[u]:idx.nameOff[u+1]]
		idx.indexName(name, u)
	}

	// 2. Load node_labels (PRIMARY KEY (node_id, label) yields rows sorted by node_id, label).
	idx.nodeLabelOff = make([]uint32, n+1)
	lstmt, err := conn.Prepare("SELECT node_id, label FROM node_labels ORDER BY node_id, label;")
	if err != nil {
		return nil, fmt.Errorf("graph: load labels: %w", err)
	}
	curSlot := uint32(0)
	for {
		hasRow, err := lstmt.Step()
		if err != nil {
			lstmt.Reset()
			return nil, fmt.Errorf("graph: load labels: %w", err)
		}
		if !hasRow {
			break
		}
		nodeID := lstmt.ColumnInt64(0)
		label := lstmt.ColumnText(1)
		u, ok := idx.idToSlot(nodeID)
		if !ok {
			continue
		}
		for curSlot < u {
			curSlot++
			idx.nodeLabelOff[curSlot] = uint32(len(idx.nodeLabelData))
		}
		lid := idx.internLabel(label)
		idx.nodeLabelData = append(idx.nodeLabelData, lid)
		idx.labelToNodes[lid] = append(idx.labelToNodes[lid], u)
	}
	if err := lstmt.Reset(); err != nil {
		return nil, fmt.Errorf("graph: load labels: %w", err)
	}
	for int(curSlot) < n {
		curSlot++
		idx.nodeLabelOff[curSlot] = uint32(len(idx.nodeLabelData))
	}

	// 3. Load edges and build per-type CSR + CSC via two-pass counting sort.
	byType := make(map[string][]edgePair, 8)
	estmt, err := conn.Prepare("SELECT source_id, target_id, type FROM edges;")
	if err != nil {
		return nil, fmt.Errorf("graph: load edges: %w", err)
	}
	for {
		hasRow, err := estmt.Step()
		if err != nil {
			estmt.Reset()
			return nil, fmt.Errorf("graph: load edges: %w", err)
		}
		if !hasRow {
			break
		}
		src, ok1 := idx.idToSlot(estmt.ColumnInt64(0))
		dst, ok2 := idx.idToSlot(estmt.ColumnInt64(1))
		if !ok1 || !ok2 {
			continue
		}
		et := estmt.ColumnText(2)
		byType[et] = append(byType[et], edgePair{src: src, dst: dst})
	}
	if err := estmt.Reset(); err != nil {
		return nil, fmt.Errorf("graph: load edges: %w", err)
	}

	for et, edges := range byType {
		adj := &edgeTypeAdj{}
		adj.buildCSR(n, edges)
		idx.edgeTypes[et] = adj
	}

	return idx, nil
}

type edgePair struct {
	src, dst uint32
}

func (idx *memIndex) dropPropsCache() {
	idx.propsCached = false
	idx.propArena = ""
	idx.propOff = nil
	idx.extraProps = nil
	idx.overrideProp = nil
	idx.propBytes = 0
}

func (idx *memIndex) numNodes() int {
	return len(idx.slotToID)
}

func (idx *memIndex) isAlive(u uint32) bool {
	return (idx.alive[u>>6] & (1 << (u & 63))) != 0
}

func (idx *memIndex) idToSlot(id int64) (uint32, bool) {
	if id >= 1 && id < int64(len(idx.directID)) {
		v := idx.directID[id]
		if v == 0 {
			return 0, false
		}
		return v - 1, true
	}
	if idx.sparseID != nil {
		u, ok := idx.sparseID[id]
		return u, ok
	}
	return 0, false
}

func (idx *memIndex) mapID(id int64, u uint32) {
	if id >= 1 && id <= maxDirectID {
		if int(id) >= len(idx.directID) {
			newLen := int(id) + 1
			if cap(idx.directID) >= newLen {
				idx.directID = idx.directID[:newLen]
			} else {
				grown := make([]uint32, newLen, max(newLen, len(idx.directID)*2))
				copy(grown, idx.directID)
				idx.directID = grown
			}
		}
		idx.directID[id] = u + 1
		return
	}
	if idx.sparseID == nil {
		idx.sparseID = make(map[int64]uint32)
	}
	idx.sparseID[id] = u
}

func (idx *memIndex) unmapID(id int64) {
	if id >= 1 && id < int64(len(idx.directID)) {
		idx.directID[id] = 0
		return
	}
	delete(idx.sparseID, id)
}

func (idx *memIndex) internTS(s string) uint32 {
	if id, ok := idx.tsMap[s]; ok {
		return id
	}
	id := uint32(len(idx.tsTable))
	idx.tsTable = append(idx.tsTable, s)
	idx.tsMap[s] = id
	return id
}

func (idx *memIndex) internLabel(label string) uint32 {
	if id, ok := idx.labelToID[label]; ok {
		return id
	}
	id := uint32(len(idx.labelNames))
	idx.labelNames = append(idx.labelNames, label)
	idx.labelToID[label] = id
	idx.labelToNodes = append(idx.labelToNodes, nil)
	return id
}

func (idx *memIndex) indexName(name string, u uint32) {
	existing, ok := idx.nameOne[name]
	if !ok {
		idx.nameOne[name] = int32(u)
		return
	}
	if existing >= 0 {
		dupIdx := len(idx.dupNames)
		idx.dupNames = append(idx.dupNames, []uint32{uint32(existing), u})
		idx.nameOne[name] = -int32(dupIdx) - 1
		return
	}
	dupIdx := int(-existing - 1)
	idx.dupNames[dupIdx] = append(idx.dupNames[dupIdx], u)
}

func (idx *memIndex) unindexName(name string, u uint32) {
	existing, ok := idx.nameOne[name]
	if !ok {
		return
	}
	if existing >= 0 {
		if uint32(existing) == u {
			delete(idx.nameOne, name)
		}
		return
	}
	dupIdx := int(-existing - 1)
	s := idx.dupNames[dupIdx]
	for i, v := range s {
		if v == u {
			s[i] = s[len(s)-1]
			s = s[:len(s)-1]
			idx.dupNames[dupIdx] = s
			if len(s) == 0 {
				delete(idx.nameOne, name)
			} else if len(s) == 1 {
				idx.nameOne[name] = int32(s[0])
			}
			return
		}
	}
}

func (idx *memIndex) nodeName(u uint32) string {
	if idx.overrideName != nil {
		if s, ok := idx.overrideName[u]; ok {
			return s
		}
	}
	if int(u) < idx.baseNodes {
		return idx.nameArena[idx.nameOff[u]:idx.nameOff[u+1]]
	}
	return idx.extraNames[int(u)-idx.baseNodes]
}

func (idx *memIndex) nodeCreatedAt(u uint32) string {
	return idx.tsTable[idx.createdIdx[u]]
}

func (idx *memIndex) nodeUpdatedAt(u uint32) string {
	return idx.tsTable[idx.updatedIdx[u]]
}

func (idx *memIndex) nodeRawProps(u uint32) string {
	if idx.overrideProp != nil {
		if s, ok := idx.overrideProp[u]; ok {
			return s
		}
	}
	if int(u) < idx.baseNodes {
		return idx.propArena[idx.propOff[u]:idx.propOff[u+1]]
	}
	return idx.extraProps[int(u)-idx.baseNodes]
}

func (idx *memIndex) nodeLabelIDs(u uint32) []uint32 {
	if idx.overrideLabel != nil {
		if l, ok := idx.overrideLabel[u]; ok {
			return l
		}
	}
	if int(u) < idx.baseNodes {
		return idx.nodeLabelData[idx.nodeLabelOff[u]:idx.nodeLabelOff[u+1]]
	}
	return idx.extraLabels[int(u)-idx.baseNodes]
}

func (idx *memIndex) hasLabel(u uint32, lid uint32) bool {
	lids := idx.nodeLabelIDs(u)
	for _, x := range lids {
		if x == lid {
			return true
		}
	}
	return false
}

func (idx *memIndex) nodeLabelStrings(u uint32) []string {
	lids := idx.nodeLabelIDs(u)
	if len(lids) == 0 {
		return nil
	}
	out := make([]string, len(lids))
	for i, lid := range lids {
		out[i] = idx.labelNames[lid]
	}
	slices.Sort(out)
	return out
}

func (idx *memIndex) applyOp(op indexOp) {
	switch op.kind {
	case opAddNode:
		idx.addNode(op.id, op.name, op.createdAt, op.updatedAt, op.rawProps, op.labels)
	case opUpdateNode:
		idx.updateNode(op.id, op.name, op.updatedAt, op.rawProps, op.labels)
	case opDeleteNode:
		idx.deleteNode(op.id)
	case opAddLabels:
		idx.addLabels(op.id, op.labels)
	case opRemoveLabels:
		idx.removeLabels(op.id, op.labels)
	case opAddEdge:
		idx.addEdge(op.srcID, op.dstID, op.edgeType)
	case opUpdateEdge:
		idx.updateEdge(op.srcID, op.dstID, op.oldType, op.edgeType)
	case opDeleteEdge:
		idx.deleteEdge(op.srcID, op.dstID, op.edgeType)
	}
}

func (idx *memIndex) addNode(id int64, name, createdAt, updatedAt, rawProps string, labels []string) {
	u := uint32(len(idx.slotToID))
	idx.slotToID = append(idx.slotToID, id)
	if int(u>>6) >= len(idx.alive) {
		idx.alive = append(idx.alive, 0)
	}
	idx.alive[u>>6] |= 1 << (u & 63)
	idx.mapID(id, u)

	idx.extraNames = append(idx.extraNames, name)
	idx.indexName(name, u)
	idx.createdIdx = append(idx.createdIdx, idx.internTS(createdAt))
	idx.updatedIdx = append(idx.updatedIdx, idx.internTS(updatedAt))

	if rawProps == "{}" {
		rawProps = ""
	}
	if idx.propsCached {
		if idx.propBytes+len(rawProps) > maxPropCacheBytes {
			idx.dropPropsCache()
		} else {
			idx.propBytes += len(rawProps)
			idx.extraProps = append(idx.extraProps, rawProps)
		}
	}

	var lids []uint32
	if len(labels) > 0 {
		lids = make([]uint32, 0, len(labels))
		for _, lbl := range labels {
			lid := idx.internLabel(lbl)
			if !slices.Contains(lids, lid) {
				lids = append(lids, lid)
				idx.labelToNodes[lid] = append(idx.labelToNodes[lid], u)
			}
		}
	}
	idx.extraLabels = append(idx.extraLabels, lids)
}

func (idx *memIndex) updateNode(id int64, name, updatedAt, rawProps string, labels []string) {
	u, ok := idx.idToSlot(id)
	if !ok {
		return
	}
	oldName := idx.nodeName(u)
	if oldName != name {
		idx.unindexName(oldName, u)
		idx.indexName(name, u)
		if int(u) < idx.baseNodes {
			if idx.overrideName == nil {
				idx.overrideName = make(map[uint32]string)
			}
			idx.overrideName[u] = name
		} else {
			idx.extraNames[int(u)-idx.baseNodes] = name
		}
	}
	idx.updatedIdx[u] = idx.internTS(updatedAt)

	if rawProps == "{}" {
		rawProps = ""
	}
	if idx.propsCached {
		oldLen := len(idx.nodeRawProps(u))
		if idx.propBytes-oldLen+len(rawProps) > maxPropCacheBytes {
			idx.dropPropsCache()
		} else {
			idx.propBytes = idx.propBytes - oldLen + len(rawProps)
			if int(u) < idx.baseNodes {
				if idx.overrideProp == nil {
					idx.overrideProp = make(map[uint32]string)
				}
				idx.overrideProp[u] = rawProps
			} else {
				idx.extraProps[int(u)-idx.baseNodes] = rawProps
			}
		}
	}

	// Replace labels.
	oldLids := idx.nodeLabelIDs(u)
	for _, lid := range oldLids {
		idx.removeNodeFromLabel(lid, u)
	}
	var newLids []uint32
	if len(labels) > 0 {
		newLids = make([]uint32, 0, len(labels))
		for _, lbl := range labels {
			lid := idx.internLabel(lbl)
			if !slices.Contains(newLids, lid) {
				newLids = append(newLids, lid)
				idx.labelToNodes[lid] = append(idx.labelToNodes[lid], u)
			}
		}
	}
	idx.setNodeLabels(u, newLids)
}

func (idx *memIndex) setNodeLabels(u uint32, lids []uint32) {
	if int(u) < idx.baseNodes {
		if idx.overrideLabel == nil {
			idx.overrideLabel = make(map[uint32][]uint32)
		}
		idx.overrideLabel[u] = lids
	} else {
		idx.extraLabels[int(u)-idx.baseNodes] = lids
	}
}

func (idx *memIndex) removeNodeFromLabel(lid, u uint32) {
	nodes := idx.labelToNodes[lid]
	for i, v := range nodes {
		if v == u {
			nodes[i] = nodes[len(nodes)-1]
			idx.labelToNodes[lid] = nodes[:len(nodes)-1]
			return
		}
	}
}

func (idx *memIndex) deleteNode(id int64) {
	u, ok := idx.idToSlot(id)
	if !ok {
		return
	}
	idx.alive[u>>6] &^= 1 << (u & 63)
	idx.hasDeleted = true
	idx.unmapID(id)
	idx.unindexName(idx.nodeName(u), u)
	for _, lid := range idx.nodeLabelIDs(u) {
		idx.removeNodeFromLabel(lid, u)
	}
	idx.setNodeLabels(u, nil)
}

func (idx *memIndex) addLabels(id int64, labels []string) {
	u, ok := idx.idToSlot(id)
	if !ok {
		return
	}
	cur := slices.Clone(idx.nodeLabelIDs(u))
	changed := false
	for _, lbl := range labels {
		lid := idx.internLabel(lbl)
		if !slices.Contains(cur, lid) {
			cur = append(cur, lid)
			idx.labelToNodes[lid] = append(idx.labelToNodes[lid], u)
			changed = true
		}
	}
	if changed {
		idx.setNodeLabels(u, cur)
	}
}

func (idx *memIndex) removeLabels(id int64, labels []string) {
	u, ok := idx.idToSlot(id)
	if !ok {
		return
	}
	cur := slices.Clone(idx.nodeLabelIDs(u))
	changed := false
	for _, lbl := range labels {
		lid, ok := idx.labelToID[lbl]
		if !ok {
			continue
		}
		if pos := slices.Index(cur, lid); pos >= 0 {
			cur = slices.Delete(cur, pos, pos+1)
			idx.removeNodeFromLabel(lid, u)
			changed = true
		}
	}
	if changed {
		idx.setNodeLabels(u, cur)
	}
}

func (idx *memIndex) addEdge(srcID, dstID int64, edgeType string) {
	src, ok1 := idx.idToSlot(srcID)
	dst, ok2 := idx.idToSlot(dstID)
	if !ok1 || !ok2 {
		return
	}
	adj := idx.edgeTypes[edgeType]
	if adj == nil {
		adj = &edgeTypeAdj{}
		idx.edgeTypes[edgeType] = adj
	}
	if adj.addOut == nil {
		adj.addOut = make(map[uint32][]uint32)
		adj.addIn = make(map[uint32][]uint32)
	}
	adj.addOut[src] = append(adj.addOut[src], dst)
	adj.addIn[dst] = append(adj.addIn[dst], src)
	adj.deltaOps++
	if adj.deltaOps > 2048 && adj.deltaOps > len(adj.outDst)/8 {
		adj.compact(idx.numNodes(), idx.alive)
	}
}

func (idx *memIndex) updateEdge(srcID, dstID int64, oldType, newType string) {
	if oldType == newType {
		return
	}
	idx.deleteEdge(srcID, dstID, oldType)
	idx.addEdge(srcID, dstID, newType)
}

func (idx *memIndex) deleteEdge(srcID, dstID int64, edgeType string) {
	src, ok1 := idx.idToSlot(srcID)
	dst, ok2 := idx.idToSlot(dstID)
	if !ok1 || !ok2 {
		return
	}
	adj := idx.edgeTypes[edgeType]
	if adj == nil {
		return
	}
	if adj.delEdges == nil {
		adj.delEdges = make(map[uint64]int32)
	}
	adj.delEdges[uint64(src)<<32|uint64(dst)]++
	adj.deltaOps++
	// Compact immediately on delete so read loops stay free of deletion checks.
	adj.compact(idx.numNodes(), idx.alive)
}

// compact folds incremental edge deltas into contiguous CSR/CSC slices and
// drops edges belonging to deleted nodes or removed via DeleteEdge.
func (adj *edgeTypeAdj) compact(n int, alive []uint64) {
	edges := make([]edgePair, 0, len(adj.outDst)+adj.deltaOps)

	isAlive := func(u uint32) bool {
		return int(u>>6) < len(alive) && (alive[u>>6]&(1<<(u&63))) != 0
	}

	del := adj.delEdges
	keep := func(src, dst uint32) bool {
		if !isAlive(src) || !isAlive(dst) {
			return false
		}
		if del != nil {
			k := uint64(src)<<32 | uint64(dst)
			if cnt := del[k]; cnt > 0 {
				if cnt == 1 {
					delete(del, k)
				} else {
					del[k] = cnt - 1
				}
				return false
			}
		}
		return true
	}

	for u := range adj.csrNodes {
		su := uint32(u)
		for _, v := range adj.outDst[adj.outOff[u]:adj.outOff[u+1]] {
			if keep(su, v) {
				edges = append(edges, edgePair{su, v})
			}
		}
	}
	for u, vs := range adj.addOut {
		for _, v := range vs {
			if keep(u, v) {
				edges = append(edges, edgePair{u, v})
			}
		}
	}

	adj.buildCSR(n, edges)
}

func (adj *edgeTypeAdj) buildCSR(n int, edges []edgePair) {
	outOff := make([]uint32, n+1)
	inOff := make([]uint32, n+1)
	for _, e := range edges {
		outOff[e.src+1]++
		inOff[e.dst+1]++
	}
	for i := 1; i <= n; i++ {
		outOff[i] += outOff[i-1]
		inOff[i] += inOff[i-1]
	}
	outDst := make([]uint32, len(edges))
	inSrc := make([]uint32, len(edges))
	outCur := make([]uint32, n)
	inCur := make([]uint32, n)
	copy(outCur, outOff[:n])
	copy(inCur, inOff[:n])
	for _, e := range edges {
		outDst[outCur[e.src]] = e.dst
		outCur[e.src]++
		inSrc[inCur[e.dst]] = e.src
		inCur[e.dst]++
	}

	adj.csrNodes = n
	adj.outOff = outOff
	adj.outDst = outDst
	adj.inOff = inOff
	adj.inSrc = inSrc
	adj.addOut = nil
	adj.addIn = nil
	adj.delEdges = nil
	adj.deltaOps = 0
}
