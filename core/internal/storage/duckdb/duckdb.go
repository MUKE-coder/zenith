// Package duckdb implements storage.EventStore on DuckDB.
package duckdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/marcboeker/go-duckdb/v2"

	"github.com/zenith/core/internal/storage"
)

// Store is a DuckDB-backed event store.
type Store struct {
	db *sql.DB
}

// abortedTx is DuckDB's complaint that the connection is sitting inside a
// transaction it has invalidated.
const abortedTx = "Current transaction is aborted"

// recoverTimeout caps the ROLLBACK that clears such a transaction. The request
// that tripped over it is already failing; the repair must not hang behind it.
const recoverTimeout = 5 * time.Second

// isAbortedTx reports whether err means the connection is stuck in an
// invalidated transaction.
//
// Matched on the message because the driver gives no typed error for it. The
// alternative -- treating every error this way -- would retry failures that
// have nothing to do with a transaction.
func isAbortedTx(err error) bool {
	return err != nil && strings.Contains(err.Error(), abortedTx)
}

// clearAbortedTx returns the connection to a usable state.
//
// DuckDB answers every statement on an invalidated transaction with the same
// error until a ROLLBACK clears it, and there is exactly one connection in the
// pool. So one invalidated transaction is not one failed request: it is every
// query the service will run afterwards -- ingestion and every client's
// dashboard alike -- until somebody restarts the process. That is an outage
// the service can end by itself, and this is how.
func (s *Store) clearAbortedTx(ctx context.Context) error {
	// Deliberately not the caller's context. This is usually reached because a
	// request failed, and a cancelled context would leave the rollback
	// undone -- which is the whole problem.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoverTimeout)
	defer cancel()

	if _, err := s.db.ExecContext(ctx, `ROLLBACK`); err == nil {
		return nil
	}

	// The rollback itself failed, so the connection cannot be salvaged.
	// Returning driver.ErrBadConn from Raw is what makes database/sql throw it
	// away instead of handing it to the next request; the pool then opens a
	// fresh one.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := conn.Raw(func(any) error { return driver.ErrBadConn }); err != nil &&
		!errors.Is(err, driver.ErrBadConn) {
		return err
	}
	return nil
}

// do runs one store operation, recovering once from an aborted transaction.
//
// The whole operation is retried rather than resumed: op is a self-contained
// query, so re-running it after the connection is clean gives the caller the
// answer it asked for instead of an error it can do nothing about.
func (s *Store) do(ctx context.Context, op func() error) error {
	err := op()
	if !isAbortedTx(err) {
		return err
	}
	if clearErr := s.clearAbortedTx(ctx); clearErr != nil {
		// Report the failure the caller actually hit, not the repair's.
		return err
	}
	return op()
}

// Open opens (or creates) the DuckDB database at path and ensures the event
// schema exists.
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := ensureDir(dir); err != nil {
			return nil, fmt.Errorf("duckdb: data dir: %w", err)
		}
	}

	db, err := sql.Open("duckdb", path)
	if err != nil {
		return nil, fmt.Errorf("duckdb: open: %w", err)
	}

	// DuckDB is single-writer; more connections buy contention, not throughput.
	db.SetMaxOpenConns(1)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("duckdb: ping: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// migrate creates the events schema.
//
// One wide, denormalized table is the point: DuckDB is columnar, so a query
// that reads three columns pays for three columns, and every dashboard number
// is a GROUP BY over exactly this shape. Joins would buy normalization that
// nothing here needs.
//
// Note what is absent. There is no IP column and no persistent visitor id --
// visitor_hash is derived from the IP and rotates daily, and the raw address is
// never written down. The schema itself is the privacy guarantee: data that is
// never stored cannot leak, be subpoenaed, or require a consent banner.
func (s *Store) migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS events (
	site_id      VARCHAR NOT NULL,
	ts           TIMESTAMP NOT NULL,
	-- 'pageview' | 'event'
	type         VARCHAR NOT NULL,
	path         VARCHAR,
	referrer     VARCHAR,
	utm_source   VARCHAR,
	utm_medium   VARCHAR,
	utm_campaign VARCHAR,
	utm_term     VARCHAR,
	utm_content  VARCHAR,
	-- ISO-3166-1 alpha-2. Country is as fine as geo ever gets.
	country      VARCHAR,
	device       VARCHAR,
	browser      VARCHAR,
	os           VARCHAR,
	-- hash(date + site + ip + ua + daily_salt). Same visitor, same day, same
	-- hash; tomorrow it is a different value and yesterday's is unlinkable.
	visitor_hash VARCHAR,
	-- Set when type = 'event'.
	event_name   VARCHAR,
	props        JSON
);`
	return s.do(ctx, func() error {
		if _, err := s.db.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("duckdb: migrate: %w", err)
		}
		return nil
	})
}

// Insert appends events to the store.
func (s *Store) Insert(ctx context.Context, events ...storage.Event) error {
	if len(events) == 0 {
		return nil
	}
	return s.do(ctx, func() error { return s.insert(ctx, events) })
}

func (s *Store) insert(ctx context.Context, events []storage.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("duckdb: begin: %w", err)
	}

	// Rolled back explicitly rather than by a bare defer, because a rollback
	// that fails is what strands the connection inside the transaction it was
	// meant to end -- and a discarded error is one nobody can act on.
	committed := false
	defer func() {
		if committed {
			return
		}
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			// The connection is still in the transaction. Clear it here, or
			// every later request inherits it.
			_ = s.clearAbortedTx(ctx)
		}
	}()

	const q = `INSERT INTO events (
		site_id, ts, type, path, referrer,
		utm_source, utm_medium, utm_campaign, utm_term, utm_content,
		country, device, browser, os, visitor_hash, event_name, props
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	stmt, err := tx.PrepareContext(ctx, q)
	if err != nil {
		return fmt.Errorf("duckdb: prepare: %w", err)
	}
	defer stmt.Close()

	for _, e := range events {
		props, err := marshalProps(e.Props)
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx,
			e.SiteID, e.TS, e.Type, e.Path, e.Referrer,
			e.UTMSource, e.UTMMedium, e.UTMCampaign, e.UTMTerm, e.UTMContent,
			e.Country, e.Device, e.Browser, e.OS, e.VisitorHash, e.EventName, props,
		); err != nil {
			return fmt.Errorf("duckdb: insert: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("duckdb: commit: %w", err)
	}
	committed = true
	return nil
}

// Ping verifies the store is reachable.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Close releases the underlying handle.
func (s *Store) Close() error {
	return s.db.Close()
}

func marshalProps(props map[string]any) (any, error) {
	if len(props) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(props)
	if err != nil {
		return nil, fmt.Errorf("duckdb: marshal props: %w", err)
	}
	return string(b), nil
}

var _ storage.EventStore = (*Store)(nil)
