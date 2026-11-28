package finance

import "github.com/jackc/pgx/v5/pgxpool"

// Store is the finance module's Postgres seam. It owns only finance tables;
// every query is workspace-scoped and resolves the caller's membership in
// the same statement (ADR D7 / Tech Spec §5.1). The pool is borrowed from the
// process — no new DSN, no second database.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore binds the module's store to the process pool. M1 adds the first
// workspace/member queries; M0 only establishes the seam.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }
