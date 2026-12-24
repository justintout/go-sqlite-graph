package graph

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
)

// openBenchGraph opens a shared-cache in-memory graph for benchmarks.
func openBenchGraph(b *testing.B) *Graph {
	b.Helper()
	uri := fmt.Sprintf("file:bench_%d?mode=memory&cache=shared", rand.Int())
	g, err := Open(uri, &Options{PoolSize: 2})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { g.Close() })
	return g
}

// buildChainGraph creates a linear chain of n nodes connected by LINK edges:
// n0 -LINK-> n1 -LINK-> n2 -LINK-> ... -LINK-> n(n-1)
// All nodes have the label "Node" and a JSON property "idx".
// Returns the first node's ID.
func buildChainGraph(b *testing.B, g *Graph, n int) int64 {
	b.Helper()
	ctx := context.Background()

	nodes := make([]*Node, n)
	for i := range n {
		nodes[i] = &Node{
			Name:       fmt.Sprintf("n%d", i),
			Labels:     []string{"Node"},
			Properties: map[string]any{"idx": i},
		}
		if err := g.CreateNode(ctx, nodes[i]); err != nil {
			b.Fatal(err)
		}
	}
	for i := range n - 1 {
		if err := g.CreateEdge(ctx, &Edge{
			SourceID: nodes[i].ID,
			TargetID: nodes[i+1].ID,
			Type:     "LINK",
		}); err != nil {
			b.Fatal(err)
		}
	}
	return nodes[0].ID
}

// buildFanoutGraph creates a tree where each node has `fanout` children, up to
// `depth` levels deep. All nodes have label "Node". The root has label "Root" too.
// Returns the root node's ID and total node count.
func buildFanoutGraph(b *testing.B, g *Graph, depth, fanout int) (rootID int64, totalNodes int) {
	b.Helper()
	ctx := context.Background()

	root := &Node{Name: "root", Labels: []string{"Node", "Root"}, Properties: map[string]any{"depth": 0}}
	if err := g.CreateNode(ctx, root); err != nil {
		b.Fatal(err)
	}

	totalNodes = 1
	currentLevel := []*Node{root}

	for d := 1; d <= depth; d++ {
		var nextLevel []*Node
		for _, parent := range currentLevel {
			for f := range fanout {
				child := &Node{
					Name:       fmt.Sprintf("d%d_f%d_%d", d, f, totalNodes),
					Labels:     []string{"Node"},
					Properties: map[string]any{"depth": d},
				}
				if err := g.CreateNode(ctx, child); err != nil {
					b.Fatal(err)
				}
				if err := g.CreateEdge(ctx, &Edge{
					SourceID: parent.ID,
					TargetID: child.ID,
					Type:     "CHILD",
				}); err != nil {
					b.Fatal(err)
				}
				totalNodes++
				nextLevel = append(nextLevel, child)
			}
		}
		currentLevel = nextLevel
	}
	return root.ID, totalNodes
}

// buildDenseGraph creates n nodes all labeled "Node", with random directed edges.
// Each node gets `edgesPerNode` random outgoing LINK edges.
// Returns a slice of all node IDs.
func buildDenseGraph(b *testing.B, g *Graph, n, edgesPerNode int) []int64 {
	b.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(42))

	ids := make([]int64, n)
	for i := range n {
		node := &Node{
			Name:       fmt.Sprintf("n%d", i),
			Labels:     []string{"Node"},
			Properties: map[string]any{"idx": i},
		}
		if err := g.CreateNode(ctx, node); err != nil {
			b.Fatal(err)
		}
		ids[i] = node.ID
	}

	for i := range n {
		targets := rng.Perm(n)
		added := 0
		for _, t := range targets {
			if t == i {
				continue
			}
			if err := g.CreateEdge(ctx, &Edge{
				SourceID: ids[i],
				TargetID: ids[t],
				Type:     "LINK",
			}); err != nil {
				b.Fatal(err)
			}
			added++
			if added >= edgesPerNode {
				break
			}
		}
	}
	return ids
}

// BenchmarkTraversalChain measures recursive CTE performance on a linear chain
// at varying hop depths. The chain has 100 nodes; we query from node 0.
func BenchmarkTraversalChain(b *testing.B) {
	g := openBenchGraph(b)
	buildChainGraph(b, g, 100)
	ctx := context.Background()

	for _, hops := range []int{1, 2, 3, 5, 10} {
		b.Run(fmt.Sprintf("hops=%d", hops), func(b *testing.B) {
			b.ResetTimer()
			for range b.N {
				res, err := g.Match("Node").
					Where("name", "=", "n0").
					Related("LINK", 1, hops).
					Run(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if res.Len() == 0 {
					b.Fatal("expected results")
				}
			}
		})
	}
}

// BenchmarkTraversalFanout measures recursive CTE performance on a tree
// with branching factor 3 at varying depths. Total nodes grow as 3^depth.
func BenchmarkTraversalFanout(b *testing.B) {
	for _, depth := range []int{2, 4, 6} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			g := openBenchGraph(b)
			_, totalNodes := buildFanoutGraph(b, g, depth, 3)
			b.Logf("tree: depth=%d fanout=3 nodes=%d", depth, totalNodes)
			ctx := context.Background()

			b.ResetTimer()
			for range b.N {
				res, err := g.Match("Root").
					Related("CHILD", 1, depth).
					Run(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if res.Len() == 0 {
					b.Fatal("expected results")
				}
			}
		})
	}
}

// BenchmarkTraversalDense measures recursive CTE performance on a dense random
// graph (500 nodes, 5 edges per node) at varying hop depths.
func BenchmarkTraversalDense(b *testing.B) {
	g := openBenchGraph(b)
	ids := buildDenseGraph(b, g, 500, 5)
	ctx := context.Background()
	startName := fmt.Sprintf("n%d", 0)
	_ = ids

	for _, hops := range []int{1, 2, 3, 5, 10} {
		b.Run(fmt.Sprintf("hops=%d", hops), func(b *testing.B) {
			b.ResetTimer()
			for range b.N {
				res, err := g.Match("Node").
					Where("name", "=", startName).
					Related("LINK", 1, hops).
					Run(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if res.Len() == 0 {
					b.Fatal("expected results")
				}
			}
		})
	}
}

// BenchmarkCreateNode measures single node creation throughput.
func BenchmarkCreateNode(b *testing.B) {
	g := openBenchGraph(b)
	ctx := context.Background()

	b.ResetTimer()
	for i := range b.N {
		n := &Node{
			Name:       fmt.Sprintf("n%d", i),
			Labels:     []string{"Bench"},
			Properties: map[string]any{"i": i},
		}
		if err := g.CreateNode(ctx, n); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCreateEdge measures single edge creation throughput
// (between two pre-existing nodes).
func BenchmarkCreateEdge(b *testing.B) {
	g := openBenchGraph(b)
	ctx := context.Background()

	a := &Node{Name: "a", Labels: []string{"Bench"}}
	z := &Node{Name: "z", Labels: []string{"Bench"}}
	g.CreateNode(ctx, a)
	g.CreateNode(ctx, z)

	b.ResetTimer()
	for i := range b.N {
		e := &Edge{
			SourceID: a.ID,
			TargetID: z.ID,
			Type:     "BENCH",
			Name:     fmt.Sprintf("e%d", i),
		}
		if err := g.CreateEdge(ctx, e); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBulkInsertTx measures bulk node+edge creation inside a single transaction.
func BenchmarkBulkInsertTx(b *testing.B) {
	for _, batchSize := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b *testing.B) {
			g := openBenchGraph(b)
			ctx := context.Background()

			b.ResetTimer()
			for range b.N {
				tx, err := g.BeginTx(ctx)
				if err != nil {
					b.Fatal(err)
				}

				var prev *Node
				for i := range batchSize {
					n := &Node{
						Name:       fmt.Sprintf("n%d", i),
						Labels:     []string{"Batch"},
						Properties: map[string]any{"i": i},
					}
					if err := tx.CreateNode(ctx, n); err != nil {
						tx.Rollback()
						b.Fatal(err)
					}
					if prev != nil {
						if err := tx.CreateEdge(ctx, &Edge{
							SourceID: prev.ID,
							TargetID: n.ID,
							Type:     "SEQ",
						}); err != nil {
							tx.Rollback()
							b.Fatal(err)
						}
					}
					prev = n
				}

				if err := tx.Commit(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkMatchSimple measures simple label match (no traversal) on a graph
// with varying node counts.
func BenchmarkMatchSimple(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("nodes=%d", n), func(b *testing.B) {
			g := openBenchGraph(b)
			ctx := context.Background()

			for i := range n {
				node := &Node{
					Name:   fmt.Sprintf("n%d", i),
					Labels: []string{"Item"},
				}
				if err := g.CreateNode(ctx, node); err != nil {
					b.Fatal(err)
				}
			}

			b.ResetTimer()
			for range b.N {
				res, err := g.Match("Item").
					Where("name", "=", "n0").
					Run(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if res.Len() != 1 {
					b.Fatalf("expected 1 result, got %d", res.Len())
				}
			}
		})
	}
}

// buildRandomGraphTx creates n "Node" nodes, each with `degree` random outgoing
// LINK edges, inside a single transaction. Node i gets props(i) as properties.
// Returns node IDs.
func buildRandomGraphTx(b *testing.B, g *Graph, n, degree int, props func(i int) map[string]any) []int64 {
	b.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(42))

	tx, err := g.BeginTx(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()

	ids := make([]int64, n)
	for i := range n {
		node := &Node{Name: fmt.Sprintf("n%d", i), Labels: []string{"Node"}, Properties: props(i)}
		if err := tx.CreateNode(ctx, node); err != nil {
			b.Fatal(err)
		}
		ids[i] = node.ID
	}
	for i := range n {
		for range degree {
			if err := tx.CreateEdge(ctx, &Edge{SourceID: ids[i], TargetID: ids[rng.Intn(n)], Type: "LINK"}); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return ids
}

// BenchmarkTraversalLarge measures traversals on a 10k-node random graph with
// 3 outgoing edges per node, where per-step cost should not grow with edge count.
func BenchmarkTraversalLarge(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any { return map[string]any{"idx": i} })
	ctx := context.Background()

	cases := []struct {
		name     string
		dir      Direction
		min, max int
	}{
		{"out/hops=1", Outgoing, 1, 1},
		{"out/hops=2", Outgoing, 1, 2},
		{"out/hops=3", Outgoing, 1, 3},
		{"out/hops=4", Outgoing, 1, 4},
		{"out/hops=6", Outgoing, 1, 6},
		{"out/hops=3-6", Outgoing, 3, 6},
		{"both/hops=1", Both, 1, 1},
		{"both/hops=3", Both, 1, 3},
		{"both/hops=4", Both, 1, 4},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			for range b.N {
				res, err := g.Match("Node").
					Where("name", "=", "n0").
					RelatedDir("LINK", c.dir, c.min, c.max).
					Run(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if res.Len() == 0 {
					b.Fatal("expected results")
				}
			}
		})
	}
}

// BenchmarkCreateNodeFile measures autocommit node creation against an on-disk database.
func BenchmarkCreateNodeFile(b *testing.B) {
	g, err := Open("file:"+b.TempDir()+"/bench.db", &Options{PoolSize: 2})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { g.Close() })
	ctx := context.Background()

	b.ResetTimer()
	for i := range b.N {
		n := &Node{Name: fmt.Sprintf("n%d", i), Labels: []string{"Bench"}, Properties: map[string]any{"i": i}}
		if err := g.CreateNode(ctx, n); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReturn measures projecting columns and property paths with Return
// against returning whole nodes, on a 6-hop traversal reaching ~700 nodes that
// each carry a 10-key property document.
func BenchmarkReturn(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any {
		return map[string]any{
			"idx": i, "email": fmt.Sprintf("user%d@example.com", i), "active": i%2 == 0,
			"score": float64(i) / 7, "city": "Springfield", "country": "US",
			"tags": []string{"a", "b", "c"}, "bio": "Lorem ipsum dolor sit amet, consectetur adipiscing elit.",
			"address": map[string]any{"street": "742 Evergreen Terrace", "zip": "49007"}, "version": 3,
		}
	})
	ctx := context.Background()

	cases := []struct {
		name string
		cols []string
	}{
		{"all", nil},
		{"id", []string{"id"}},
		{"name", []string{"name"}},
		{"name+2props", []string{"name", "email", "score"}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			for range b.N {
				q := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 6)
				if c.cols != nil {
					q = q.Return(c.cols...)
				}
				res, err := q.Run(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if res.Len() == 0 {
					b.Fatal("expected results")
				}
			}
		})
	}
}

// BenchmarkBreadthFirst compares the default walk with BreadthFirst on graph
// shapes where each wins: chains and trees never revisit nodes, while dense
// graphs with cycles revisit them at many depths.
func BenchmarkBreadthFirst(b *testing.B) {
	ctx := context.Background()
	chain := openBenchGraph(b)
	buildChainGraph(b, chain, 100)
	tree := openBenchGraph(b)
	buildFanoutGraph(b, tree, 6, 3)
	dense := openBenchGraph(b)
	buildDenseGraph(b, dense, 500, 5)
	large := openBenchGraph(b)
	buildRandomGraphTx(b, large, 10000, 3, func(i int) map[string]any { return nil })

	cases := []struct {
		name  string
		query func() *Query
	}{
		{"chain/hops=10", func() *Query { return chain.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 10) }},
		{"tree/depth=6", func() *Query { return tree.Match("Root").Related("CHILD", 1, 6) }},
		{"dense/hops=5", func() *Query { return dense.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 5) }},
		{"dense/hops=10", func() *Query { return dense.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 10) }},
		{"large/out/hops=6", func() *Query { return large.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 6) }},
		{"large/both/hops=4", func() *Query {
			return large.Match("Node").Where("name", "=", "n0").RelatedDir("LINK", Both, 1, 4)
		}},
	}
	for _, c := range cases {
		for _, bfs := range []bool{false, true} {
			name := c.name + "/default"
			if bfs {
				name = c.name + "/breadth-first"
			}
			b.Run(name, func(b *testing.B) {
				for range b.N {
					q := c.query()
					if bfs {
						q = q.BreadthFirst()
					}
					res, err := q.Run(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if res.Len() == 0 {
						b.Fatal("expected results")
					}
				}
			})
		}
	}
}

// BenchmarkColdLoad measures cold-start index build time from an on-disk
// SQLite database (10k nodes, 30k edges) on first query after Open.
func BenchmarkColdLoad(b *testing.B) {
	uri := "file:" + b.TempDir() + "/cold.db"
	ctx := context.Background()
	seed, err := Open(uri, &Options{PoolSize: 2})
	if err != nil {
		b.Fatal(err)
	}
	buildRandomGraphTx(b, seed, 10000, 3, func(i int) map[string]any { return map[string]any{"idx": i} })
	seed.Close()

	b.ResetTimer()
	for range b.N {
		g, err := Open(uri, &Options{PoolSize: 2})
		if err != nil {
			b.Fatal(err)
		}
		res, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 3).Return("name").Run(ctx)
		if err != nil || res.Len() == 0 {
			g.Close()
			b.Fatalf("cold query failed: %v", err)
		}
		g.Close()
	}
}

// BenchmarkMixedReadWrite measures interleaved traversals (90%) and live edge
// mutations (10%) on a 10k-node graph with a warm index.
func BenchmarkMixedReadWrite(b *testing.B) {
	g := openBenchGraph(b)
	ids := buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any { return map[string]any{"idx": i} })
	ctx := context.Background()
	// Warm index before timing.
	if _, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 3).Return("name").Run(ctx); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := range b.N {
		if i%10 == 0 {
			e := &Edge{SourceID: ids[i%len(ids)], TargetID: ids[(i*7+1)%len(ids)], Type: "LINK"}
			if err := g.CreateEdge(ctx, e); err != nil {
				b.Fatal(err)
			}
		} else {
			res, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 3).Return("name").Run(ctx)
			if err != nil || res.Len() == 0 {
				b.Fatalf("mixed read failed: %v", err)
			}
		}
	}
}

// BenchmarkWhereJSON measures JSON property filtering on a 10k-node graph.
func BenchmarkWhereJSON(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any {
		return map[string]any{"idx": i, "address": map[string]any{"city": fmt.Sprintf("city%d", i%100)}}
	})
	ctx := context.Background()

	b.Run("range", func(b *testing.B) {
		for range b.N {
			res, err := g.Match("Node").WhereJSON("idx", ">=", 9900).Return("name").Run(ctx)
			if err != nil || res.Len() != 100 {
				b.Fatalf("got %d, %v", res.Len(), err)
			}
		}
	})
	b.Run("nested", func(b *testing.B) {
		for range b.N {
			res, err := g.Match("Node").WhereJSON("address.city", "=", "city42").Return("name").Run(ctx)
			if err != nil || res.Len() != 100 {
				b.Fatalf("got %d, %v", res.Len(), err)
			}
		}
	})
}

// BenchmarkWithLabels measures 4-hop traversal returning node labels on a 10k-node graph.
func BenchmarkWithLabels(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any { return nil })
	ctx := context.Background()

	b.ResetTimer()
	for range b.N {
		res, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 4).Return("name").WithLabels().Run(ctx)
		if err != nil || res.Len() == 0 {
			b.Fatalf("got %v", err)
		}
	}
}

// BenchmarkEdgesBetween measures induced subgraph edge lookup among reached nodes.
func BenchmarkEdgesBetween(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any { return nil })
	ctx := context.Background()

	res, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 4).Return("id").Run(ctx)
	if err != nil {
		b.Fatal(err)
	}
	ids := make([]int64, res.Len())
	for i, n := range res.Nodes() {
		ids[i] = n.ID
	}

	b.ResetTimer()
	for range b.N {
		edges, err := g.EdgesBetween(ctx, ids, "LINK")
		if err != nil {
			b.Fatal(err)
		}
		if len(edges) == 0 {
			b.Fatal("expected edges")
		}
	}
}

// BenchmarkCount measures traversal cardinality queries on a 10k-node graph.
func BenchmarkCount(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any { return nil })
	ctx := context.Background()

	for _, hops := range []int{1, 3, 6} {
		b.Run(fmt.Sprintf("hops=%d", hops), func(b *testing.B) {
			for range b.N {
				n, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, hops).Count(ctx)
				if err != nil || n == 0 {
					b.Fatalf("count=%d err=%v", n, err)
				}
			}
		})
	}
}

// BenchmarkParallelTraversal measures multi-core concurrent traversal scaling.
func BenchmarkParallelTraversal(b *testing.B) {
	g := openBenchGraph(b)
	buildRandomGraphTx(b, g, 10000, 3, func(i int) map[string]any { return nil })
	ctx := context.Background()
	if _, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 3).Return("name").Run(ctx); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res, err := g.Match("Node").Where("name", "=", "n0").Related("LINK", 1, 3).Return("name").Run(ctx)
			if err != nil || res.Len() == 0 {
				b.Error(err)
				return
			}
		}
	})
}
