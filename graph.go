// Package graph is a labeled property graph database stored in SQLite.
//
// Nodes carry labels, a name, and JSON properties. Edges are directed and
// typed. Match starts a query builder that compiles traversals to SQL.
package graph

import (
	"context"
	"fmt"
	"sync"

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitemigration"
	"zombiezen.com/go/sqlite/sqlitex"
)

// Options configures graph database opening behavior.
type Options struct {
	// PoolSize sets the connection pool size. Defaults to 10 if <= 0.
	PoolSize int
	// AutoMigrate controls whether Open() automatically runs schema migrations.
	// Defaults to true. Set to a pointer to false to disable.
	AutoMigrate *bool
}

// Graph is the main handle to a labeled property graph stored in SQLite.
type Graph struct {
	migPool *sqlitemigration.Pool
	rawPool *sqlitex.Pool
	uri     string

	idxMu sync.RWMutex
	idx   *memIndex
}

// openFlags enables WAL so pooled readers do not block on, or get blocked by,
// the single writer, and commits append to the log instead of rewriting pages.
const openFlags = sqlite.OpenReadWrite | sqlite.OpenCreate | sqlite.OpenURI | sqlite.OpenWAL

var connPragmas = []string{
	"PRAGMA foreign_keys = ON;",
	"PRAGMA synchronous = NORMAL;",
	"PRAGMA temp_store = MEMORY;",
	"PRAGMA cache_size = -64000;",
	"PRAGMA mmap_size = 268435456;",
	"PRAGMA busy_timeout = 5000;",
}

func prepareConn(conn *sqlite.Conn) error {
	for _, p := range connPragmas {
		if err := sqlitex.ExecuteTransient(conn, p, nil); err != nil {
			return err
		}
	}
	return nil
}

// Open opens (or creates) a graph database at the given path.
// By default it auto-migrates the schema on first connection.
func Open(uri string, opts *Options) (*Graph, error) {
	if opts == nil {
		opts = &Options{}
	}
	poolSize := opts.PoolSize
	if poolSize <= 0 {
		poolSize = 10
	}

	autoMigrate := true
	if opts.AutoMigrate != nil {
		autoMigrate = *opts.AutoMigrate
	}

	g := &Graph{uri: uri}

	if autoMigrate {
		pool := sqlitemigration.NewPool(uri, graphSchema(), sqlitemigration.Options{
			PoolSize: poolSize,
			Flags:    openFlags,
			PrepareConn: func(conn *sqlite.Conn) error {
				return prepareConn(conn)
			},
		})
		g.migPool = pool
	} else {
		pool, err := sqlitex.NewPool(uri, sqlitex.PoolOptions{
			PoolSize: poolSize,
			Flags:    openFlags,
			PrepareConn: func(conn *sqlite.Conn) error {
				return prepareConn(conn)
			},
		})
		if err != nil {
			return nil, fmt.Errorf("graph: open pool: %w", err)
		}
		g.rawPool = pool
	}

	return g, nil
}

// Migrate explicitly applies schema migrations. Only needed when AutoMigrate is false.
func (g *Graph) Migrate(ctx context.Context) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	defer g.put(conn)
	return sqlitemigration.Migrate(ctx, conn, graphSchema())
}

// Close closes the database connection pool.
func (g *Graph) Close() error {
	if g.migPool != nil {
		return g.migPool.Close()
	}
	if g.rawPool != nil {
		return g.rawPool.Close()
	}
	return nil
}

func (g *Graph) conn(ctx context.Context) (*sqlite.Conn, error) {
	if g.migPool != nil {
		conn, err := g.migPool.Get(ctx)
		if err != nil {
			return nil, fmt.Errorf("graph: could not get connection from pool: %w", err)
		}
		return conn, nil
	}
	conn, err := g.rawPool.Take(ctx)
	if err != nil {
		return nil, fmt.Errorf("graph: could not get connection from pool: %w", err)
	}
	return conn, nil
}

func (g *Graph) put(conn *sqlite.Conn) {
	if g.migPool != nil {
		g.migPool.Put(conn)
		return
	}
	g.rawPool.Put(conn)
}

// Reload rebuilds the in-memory graph index from SQLite. Call this only if an
// external connection modified the database file directly.
func (g *Graph) Reload(ctx context.Context) error {
	conn, err := g.conn(ctx)
	if err != nil {
		return err
	}
	defer g.put(conn)
	idx, err := loadIndex(conn)
	if err != nil {
		return err
	}
	g.idxMu.Lock()
	g.idx = idx
	g.idxMu.Unlock()
	return nil
}

func (g *Graph) hasIndex() bool {
	g.idxMu.RLock()
	ok := g.idx != nil
	g.idxMu.RUnlock()
	return ok
}

func (g *Graph) applyIndexOp(op indexOp) {
	g.idxMu.Lock()
	if g.idx != nil {
		g.idx.applyOp(op)
	}
	g.idxMu.Unlock()
}

// acquireIndexRLock ensures the index is loaded and returns it with g.idxMu
// read-locked. Callers must call g.idxMu.RUnlock() when done.
func (g *Graph) acquireIndexRLock(ctx context.Context) (*memIndex, error) {
	for {
		g.idxMu.RLock()
		if g.idx != nil {
			return g.idx, nil
		}
		g.idxMu.RUnlock()

		g.idxMu.Lock()
		if g.idx == nil {
			conn, err := g.conn(ctx)
			if err != nil {
				g.idxMu.Unlock()
				return nil, err
			}
			idx, err := loadIndex(conn)
			g.put(conn)
			if err != nil {
				g.idxMu.Unlock()
				return nil, err
			}
			g.idx = idx
		}
		g.idxMu.Unlock()
	}
}
