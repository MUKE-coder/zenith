package duckdb_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zenith/core/internal/storage"
	"github.com/zenith/core/internal/storage/duckdb"
)

// abortTransaction leaves the pool's connection inside a transaction DuckDB
// has invalidated -- the state a production outage was spent in, where every
// statement comes back "Current transaction is aborted (please ROLLBACK)".
//
// There is exactly one connection (SetMaxOpenConns(1)), so leaving a
// transaction open on it is enough: the next caller is handed the same one.
func abortTransaction(t *testing.T, s *duckdb.Store) {
	t.Helper()
	ctx := context.Background()

	if _, err := s.DB().ExecContext(ctx, `BEGIN TRANSACTION`); err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Invalidates the transaction without ending it.
	_, err := s.DB().ExecContext(ctx,
		`INSERT INTO events (site_id, ts) VALUES (?, ?)`, "site-1", "not-a-timestamp")
	if err == nil {
		t.Fatal("expected the bad insert to fail")
	}
}

func sampleEvent(ts time.Time) storage.Event {
	return storage.Event{
		SiteID: "site-1", TS: ts, Type: "pageview", Path: "/pricing",
		Referrer: "news.ycombinator.com", Country: "UG", Device: "desktop",
		Browser: "Chrome", OS: "Linux", VisitorHash: "visitor-1",
	}
}

// Every read and write must survive a connection stranded in an aborted
// transaction. Before this was handled, one such transaction ended ingestion
// and every client's dashboard until the process was restarted by hand.
func TestRecoversFromAbortedTransaction(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	q := storage.Query{SiteID: "site-1", From: now.Add(-24 * time.Hour), To: now.Add(time.Hour)}

	cases := []struct {
		name string
		call func(*duckdb.Store) error
	}{
		{"Insert", func(s *duckdb.Store) error {
			return s.Insert(ctx, sampleEvent(now.Add(-time.Minute)))
		}},
		{"Summary", func(s *duckdb.Store) error {
			_, err := s.Summary(ctx, q)
			return err
		}},
		{"Timeseries", func(s *duckdb.Store) error {
			_, err := s.Timeseries(ctx, q, storage.GranularityDay)
			return err
		}},
		{"Breakdown", func(s *duckdb.Store) error {
			_, err := s.Breakdown(ctx, q, storage.DimPath)
			return err
		}},
		{"EntryPages", func(s *duckdb.Store) error {
			_, err := s.EntryPages(ctx, q)
			return err
		}},
		{"ExitPages", func(s *duckdb.Store) error {
			_, err := s.ExitPages(ctx, q)
			return err
		}},
		{"Events", func(s *duckdb.Store) error {
			_, err := s.Events(ctx, q)
			return err
		}},
		{"EventProps", func(s *duckdb.Store) error {
			_, err := s.EventProps(ctx, q, "signup")
			return err
		}},
		{"Realtime", func(s *duckdb.Store) error {
			_, err := s.Realtime(ctx, "site-1")
			return err
		}},
		{"DeleteSite", func(s *duckdb.Store) error {
			return s.DeleteSite(ctx, "site-2")
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			if err := s.Insert(ctx, sampleEvent(now.Add(-2*time.Hour))); err != nil {
				t.Fatalf("seed: %v", err)
			}

			abortTransaction(t, s)

			if err := tc.call(s); err != nil {
				t.Fatalf("%s did not recover: %v", tc.name, err)
			}
		})
	}
}

// Recovery is not a one-off: a connection can be stranded again later, and the
// second time must heal like the first.
func TestRecoversRepeatedly(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Now().UTC()

	for i := range 3 {
		abortTransaction(t, s)

		if err := s.Insert(ctx, sampleEvent(now.Add(-time.Duration(i)*time.Minute))); err != nil {
			t.Fatalf("round %d: insert did not recover: %v", i, err)
		}
		if _, err := s.Realtime(ctx, "site-1"); err != nil {
			t.Fatalf("round %d: realtime did not recover: %v", i, err)
		}
	}

	// The writes landed rather than being swallowed by the recovery.
	q := storage.Query{SiteID: "site-1", From: now.Add(-24 * time.Hour), To: now.Add(time.Hour)}
	summary, err := s.Summary(ctx, q)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.Pageviews != 3 {
		t.Errorf("pageviews = %d, want 3: recovery must retry the write, not drop it", summary.Pageviews)
	}
}

// A real error must still reach the caller. Recovering from an aborted
// transaction must not turn every failure into a silent retry.
func TestRealErrorsStillSurface(t *testing.T) {
	ctx := context.Background()
	s := open(t)

	if _, err := s.Summary(ctx, storage.Query{}); err == nil {
		t.Error("a query with no site id must be refused")
	}
	if err := s.DeleteSite(ctx, ""); err == nil {
		t.Error("a delete with no site id must be refused")
	}

	_, err := s.Breakdown(ctx, storage.Query{
		SiteID: "site-1", From: time.Now().Add(-time.Hour), To: time.Now(),
	}, storage.Dimension("not_a_column"))
	if err == nil {
		t.Error("an unknown dimension must be refused")
	}
	if err != nil && !strings.Contains(err.Error(), "unsupported dimension") {
		t.Errorf("unexpected error: %v", err)
	}
}
