# Benchmarks

```
go test -bench=. -benchmem .
```

Results on an Apple M3 Max (`darwin/arm64`), in-memory database unless noted:

```
BenchmarkTraversalChain/hops=1                          348.5 ns    920 B/op       6 allocs/op  (100-node chain)
BenchmarkTraversalChain/hops=10                          1.71 µs   4819 B/op      24 allocs/op

BenchmarkTraversalFanout/depth=2                         1.89 µs   5763 B/op      28 allocs/op  (13 nodes)
BenchmarkTraversalFanout/depth=4                        16.88 µs  52742 B/op     244 allocs/op  (121 nodes)
BenchmarkTraversalFanout/depth=6                       412.64 µs 554950 B/op    8743 allocs/op  (1093 nodes)

BenchmarkTraversalDense/hops=1                          985.0 ns   2681 B/op      16 allocs/op  (500 nodes, 5 edges/node)
BenchmarkTraversalDense/hops=3                          21.58 µs  60218 B/op     345 allocs/op
BenchmarkTraversalDense/hops=10                         79.18 µs 223172 B/op    1245 allocs/op

BenchmarkTraversalLarge/out/hops=1                      665.1 ns   1824 B/op      13 allocs/op  (10k nodes, 3 edges/node)
BenchmarkTraversalLarge/out/hops=3                       6.01 µs  17681 B/op     121 allocs/op
BenchmarkTraversalLarge/out/hops=6                     366.27 µs 513640 B/op    8124 allocs/op
BenchmarkTraversalLarge/both/hops=1                      1.10 µs   3169 B/op      22 allocs/op
BenchmarkTraversalLarge/both/hops=3                     31.63 µs  97426 B/op     652 allocs/op
BenchmarkTraversalLarge/both/hops=4                    159.15 µs 504524 B/op    3363 allocs/op

BenchmarkReturn/all                                      2.91 ms 2325110 B/op  48763 allocs/op  (6 hops over 10k nodes, 10 props/node)
BenchmarkReturn/id                                      12.34 µs   98818 B/op      4 allocs/op
BenchmarkReturn/name                                    14.13 µs   98821 B/op      4 allocs/op
BenchmarkReturn/name+2props                            411.68 µs  464399 B/op   4065 allocs/op

BenchmarkMatchSimple/nodes=100                          241.0 ns     632 B/op      5 allocs/op
BenchmarkMatchSimple/nodes=10000                        231.8 ns     633 B/op      5 allocs/op

BenchmarkWhereJSON/range                               593.52 µs   10870 B/op      5 allocs/op  (10k nodes scanned)
BenchmarkWhereJSON/nested                              486.27 µs   10871 B/op      5 allocs/op  (10k nodes, nested path)
BenchmarkWithLabels                                      4.42 µs   14365 B/op    125 allocs/op  (4 hops on 10k nodes)
BenchmarkEdgesBetween                                  116.67 µs   35939 B/op    740 allocs/op
BenchmarkCount/hops=1                                   162.5 ns     448 B/op      1 allocs/op
BenchmarkCount/hops=3                                   507.8 ns     448 B/op      1 allocs/op
BenchmarkCount/hops=6                                    4.84 µs     448 B/op      1 allocs/op
BenchmarkParallelTraversal                              982.1 ns    4282 B/op      5 allocs/op  (14 cores, 3 hops on 10k nodes)

BenchmarkColdLoad                                        7.69 ms 4909921 B/op  80518 allocs/op  (on disk, 10k nodes, 30k edges)
BenchmarkMixedReadWrite                                  2.64 µs    5329 B/op      5 allocs/op  (90% 3-hop reads, 10% live writes)
BenchmarkCreateNode                                     15.41 µs    1071 B/op     21 allocs/op
BenchmarkCreateNodeFile                                 38.26 µs     998 B/op     15 allocs/op  (on disk, WAL)
BenchmarkCreateEdge                                      6.68 µs     619 B/op     10 allocs/op
BenchmarkBulkInsertTx/batch=1000                         7.22 ms  555791 B/op  13519 allocs/op
```

## Comparison vs C SQLite and GraphQLite

[`bench/compare`](bench/compare) loads the same graphs into `go-sqlite-graph` (`ours`, pure Go), raw SQL recursive CTEs on C SQLite (`ours-sql-on-c`, `mattn/go-sqlite3`), and [GraphQLite](https://github.com/colliery-io/graphqlite) v1.0.0 (`cypher_rows` C/Rust extension), verifying identical result counts across all three engines on an Apple M3 Max:

| Workload | Reached | `ours` (pure Go) | `ours-sql-on-c` (C SQLite) | `graphqlite` (C/Rust ext) | vs C SQLite | vs GraphQLite |
|---|---:|---:|---:|---:|---:|---:|
| `random-10k` `out/hops=1` | 3 | **341 ns** | 4.67 µs | 9.70 µs | 13.7x | 28.4x |
| `random-10k` `out/hops=2` | 12 | **571 ns** | 13.91 µs | 38.28 µs | 24.4x | 67.1x |
| `random-10k` `out/hops=3` | 38 | **1.19 µs** | 32.29 µs | 95.46 µs | 27.2x | 80.4x |
| `random-10k` `out/hops=1..5` | 337 | **6.57 µs** | 280.35 µs | 929.65 µs | 42.7x | 141.5x |
| `powerlaw-100k` `out/hops=1` | 1 | **235 ns** | 3.86 µs | 8.81 µs | 16.4x | 37.4x |
| `powerlaw-100k` `out/hops=2` | 6 | **340 ns** | 10.73 µs | 30.57 µs | 31.5x | 89.9x |
| `powerlaw-100k` `out/hops=3` | 27 | **714 ns** | 25.29 µs | 90.74 µs | 35.4x | 127.2x |
| `powerlaw-100k` `out/hops=1..5` | 362 | **5.93 µs** | 339.10 µs | 2.31 ms | 57.2x | 389.2x |
| `powerlaw-100k` `hub-in/hops=1` | 10,048 | **108.99 µs** | 5.70 ms | 38.69 ms | 52.3x | 354.9x |
| `powerlaw-100k` `hub-in/hops=2` | 45,181 | **515.05 µs** | 90.08 ms | 280.69 ms | 174.9x | 545.0x |

Bulk load times into SQLite (`powerlaw-100k`, 100k nodes + 500k edges in one transaction): `ours` **2.90s** (pure Go) vs `graphqlite` **2.49s** (C SQLite).

## Notes

- Traversal cost scales in `O(reached)` via touched-word sparse bitsets over contiguous CSR/CSC slices, independent of total graph size: a 1-hop traversal takes 235 ns on 100k nodes / 500k edges and 341 ns on 10k nodes / 30k edges.
- Dense cyclic graphs are handled automatically with single-expansion BFS; 10 hops on the 500-node dense graph takes 79 µs (down from 9.6 ms before the CSR engine).
- `Return("id")` and `Return("name")` slab-allocate result nodes and slice immutable arena strings, using 4–8 allocations total even when returning 45,181 nodes.
- Cold load from disk into the in-memory CSR index runs lazily on the first read query (~7.7 ms for 10k nodes / 30k edges) and adds zero overhead to write-only bulk loads.
