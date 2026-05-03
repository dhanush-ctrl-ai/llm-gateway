package observe

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

const createTable = `
CREATE TABLE IF NOT EXISTS request_logs (
    id         BIGSERIAL PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    data       JSONB       NOT NULL
)`

// PostgresStore implements Store using a pgxpool connection pool.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore connects to Postgres, bootstraps the schema, and returns
// a ready-to-use store.
func NewPostgresStore(ctx context.Context, dsn string, maxConns int32) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("observe: parse dsn: %w", err)
	}
	cfg.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("observe: connect: %w", err)
	}

	if _, err := pool.Exec(ctx, createTable); err != nil {
		pool.Close()
		return nil, fmt.Errorf("observe: bootstrap schema: %w", err)
	}

	return &PostgresStore{pool: pool}, nil
}

// Insert writes a single RequestLog as JSONB. pgx marshals the Go struct
// natively so no intermediate json.Marshal call is needed.
func (s *PostgresStore) Insert(ctx context.Context, entry RequestLog) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO request_logs (data) VALUES ($1)`,
		entry,
	)
	return err
}

// Close releases pool connections.
func (s *PostgresStore) Close() { s.pool.Close() }
