// Package store keeps the API's sandbox records in Postgres (L2 "State that survives"): if the API process dies,
// the records are still there when it comes back.
package store

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// Sandbox states.
const (
	Pending  = "pending"  // the record is saved; the container may or may not exist yet
	Running  = "running"  // the container was made and started
	Failed   = "failed"   // the runtime's Create returned an error
	Deleting = "deleting" // a delete has started
)

// Sandbox is the API's record of one sandbox.
type Sandbox struct {
	ID        string    `json:"id"`
	RuntimeID string    `json:"runtime_id"` // the container ID
	Image     string    `json:"image"`
	Cmd       []string  `json:"cmd"`
	State     string    `json:"state"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	CreateMS  int64     `json:"create_ms"`

	BasePIDs []int32 `json:"-"` // the sandbox's own processes, seen right after create; never counted as leaks
}

type Store struct {
	db *pgxpool.Pool
}

// Open connects to Postgres and creates the tables if they don't exist.
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(ctx, schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() { s.db.Close() }

// Claim saves a new pending sandbox. With a key, it first claims the key, in the same transaction:
//
//	BEGIN
//	  INSERT the key        only one request can save it (primary key); a second one waits here
//	                        until the first commits, then is refused
//	  INSERT the sandbox    state pending
//	COMMIT                  both rows are real together, or neither is
//
// It returns (the new sandbox, true) for the winner. A request whose key was already claimed gets (the sandbox saved
// with that key, false) and must do no work. An empty key means no claim: every call makes a new sandbox.
func (s *Store) Claim(ctx context.Context, key string, sb Sandbox) (Sandbox, bool, error) {
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if key != "" {
			if _, err := tx.Exec(ctx,
				`INSERT INTO idempotency_keys (key, sandbox_id) VALUES ($1, $2)`, key, sb.ID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO sandboxes (id, image, cmd, state, created_at) VALUES ($1, $2, $3, $4, $5)`,
			sb.ID, sb.Image, sb.Cmd, sb.State, sb.CreatedAt)
		return err
	})
	if err == nil {
		return sb, true, nil
	}
	if !keyTaken(err) {
		return Sandbox{}, false, err
	}
	// The key was claimed first by another request. Our transaction was rolled back, so nothing of ours was saved.
	// Answer with what the winner saved.
	got, err := s.byKey(ctx, key)
	return got, false, err
}

// keyTaken: the INSERT broke idempotency_keys' primary key (Postgres error 23505, unique_violation).
func keyTaken(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "idempotency_keys_pkey"
}

const cols = `id, runtime_id, image, cmd, state, error, created_at, create_ms, base_pids`

func scan(row pgx.Row) (Sandbox, error) {
	var sb Sandbox
	err := row.Scan(&sb.ID, &sb.RuntimeID, &sb.Image, &sb.Cmd, &sb.State, &sb.Error, &sb.CreatedAt, &sb.CreateMS,
		&sb.BasePIDs)
	return sb, err
}

// ErrNotFound: no sandbox with that ID (or key).
var ErrNotFound = errors.New("no such sandbox")

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Store) byKey(ctx context.Context, key string) (Sandbox, error) {
	sb, err := scan(s.db.QueryRow(ctx,
		`SELECT `+cols+` FROM sandboxes WHERE id = (SELECT sandbox_id FROM idempotency_keys WHERE key = $1)`, key))
	return sb, notFound(err)
}

func (s *Store) Get(ctx context.Context, id string) (Sandbox, error) {
	sb, err := scan(s.db.QueryRow(ctx, `SELECT `+cols+` FROM sandboxes WHERE id = $1`, id))
	return sb, notFound(err)
}

// List returns every sandbox, oldest first; with a state, only the sandboxes in that state.
func (s *Store) List(ctx context.Context, state string) ([]Sandbox, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+cols+` FROM sandboxes WHERE $1 = '' OR state = $1 ORDER BY created_at, id`, state)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Sandbox, error) { return scan(r) })
}

// MarkRunning records that the container exists and has started.
func (s *Store) MarkRunning(ctx context.Context, id, runtimeID string, createMS int64, basePIDs []int32) error {
	return s.update(ctx,
		`UPDATE sandboxes SET state = 'running', runtime_id = $2, create_ms = $3, base_pids = $4, error = ''
		 WHERE id = $1`, id, runtimeID, createMS, basePIDs)
}

// MarkFailed records that the runtime's Create returned an error.
func (s *Store) MarkFailed(ctx context.Context, id, runtimeID string, createMS int64, msg string) error {
	return s.update(ctx,
		`UPDATE sandboxes SET state = 'failed', runtime_id = $2, create_ms = $3, error = $4 WHERE id = $1`,
		id, runtimeID, createMS, msg)
}

// SetState changes only the state.
func (s *Store) SetState(ctx context.Context, id, state string) error {
	return s.update(ctx, `UPDATE sandboxes SET state = $2 WHERE id = $1`, id, state)
}

// Delete removes the record (and, by ON DELETE CASCADE, its key).
func (s *Store) Delete(ctx context.Context, id string) error {
	return s.update(ctx, `DELETE FROM sandboxes WHERE id = $1`, id)
}

func (s *Store) update(ctx context.Context, sql string, args ...any) error {
	tag, err := s.db.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
