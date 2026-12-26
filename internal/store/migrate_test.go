package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
)

// withMigrations makes this process an eve that knows only ms, for the rest of the test.
func withMigrations(t *testing.T, ms []string) {
	t.Helper()
	all := migrations
	migrations = ms
	t.Cleanup(func() { migrations = all })
}

// beforeIndexes is the number of migrations before the ones that index jobs and outbox.
func beforeIndexes(t *testing.T) int {
	t.Helper()
	i := slices.IndexFunc(migrations, func(m string) bool { return strings.HasPrefix(m, "CREATE INDEX jobs_created ") })
	if i < 0 {
		t.Fatal("no migration creates jobs_created")
	}
	return i
}

func version(t *testing.T, s *Store) int {
	t.Helper()
	var v int
	if err := s.db.QueryRow(`SELECT v FROM schema_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func indexes(t *testing.T, s *Store) string {
	t.Helper()
	var names string
	if err := s.db.QueryRow(`SELECT group_concat(name, ' ') FROM (SELECT name FROM sqlite_schema WHERE type = 'index' ORDER BY name)`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	return names
}

func ids(jobs []Job) string {
	var out []string
	for _, j := range jobs {
		out = append(out, j.ID)
	}
	return strings.Join(out, " ")
}

func TestIndexMigrationOfAnExistingDatabase(t *testing.T) {
	path, ctx, all := filepath.Join(t.TempDir(), "eve.db"), context.Background(), migrations
	withMigrations(t, all[:beforeIndexes(t)])
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return clock })
	for i := range 12 {
		clock = clock.Add(time.Duration(i%3) * time.Millisecond) // some jobs share a created_at
		j, _, err := s.CreateJob(ctx, newJob([]string{"driver", "lineage"}[i%2], "abc", ""))
		if err != nil {
			t.Fatal(err)
		}
		if i%4 != 0 {
			if _, _, err := s.Transition(ctx, j.ID, Transition{To: api.StateFailed, Deliveries: func(Job) []NewDelivery {
				return []NewDelivery{{Event: api.NotifyFailed, TargetKind: "t3", TargetAddress: "a"}, {Event: api.NotifyFailed, TargetKind: "t3", TargetAddress: "b"}}
			}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(s *Store) string {
		var out []string
		for _, f := range []Filter{{}, {Limit: 5}, {App: "driver"}, {State: api.StateFailed}, {App: "driver", State: api.StateFailed}} {
			jobs, err := s.List(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%+v: %s", f, ids(jobs)))
		}
		un, err := s.Unfinished(ctx)
		if err != nil || len(un) != 3 {
			t.Fatal(len(un), err)
		}
		out = append(out, "unfinished: "+ids(un))
		jobs, _ := s.List(ctx, Filter{})
		for _, j := range jobs {
			rows, err := s.OutboxForJob(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				out = append(out, fmt.Sprint(r.JobID, r.ID, r.TargetAddress))
			}
		}
		return strings.Join(out, "\n")
	}
	before := read(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// `eve serve` and a CLI command may open the old database at the same moment.
	migrations = all
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(path)
			if err != nil {
				t.Error(err)
				return
			}
			_ = s.Close()
		}()
	}
	wg.Wait()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if v := version(t, s); v != len(all) {
		t.Fatalf("schema version %d, want %d", v, len(all))
	}
	for _, name := range []string{"jobs_created", "jobs_unfinished", "outbox_job"} {
		if !strings.Contains(indexes(t, s), name) {
			t.Fatalf("no index %s in %s", name, indexes(t, s))
		}
	}
	if after := read(s); after != before {
		t.Fatalf("the migration changed what queries return, or their order:\n%s\n--- was\n%s", after, before)
	}
}

func TestOlderEveOpensANewerDatabase(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "eve.db"), context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want, names := version(t, s), indexes(t, s)
	_ = s.Close()
	withMigrations(t, migrations[:beforeIndexes(t)])
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	j, _, err := s.CreateJob(ctx, newJob("driver", "abc", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Transition(ctx, j.ID, Transition{To: api.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	if v := version(t, s); v != want || indexes(t, s) != names {
		t.Fatalf("an older eve changed the schema: version %d, want %d; indexes %s", v, want, indexes(t, s))
	}
}

func TestFailedMigrationLeavesNothingBehind(t *testing.T) {
	path, all := filepath.Join(t.TempDir(), "eve.db"), migrations
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	// Stops halfway, as a crash or a full disk would.
	withMigrations(t, append(slices.Clone(all), `CREATE INDEX jobs_half ON jobs(verb); INSERT INTO missing VALUES (1)`))
	if s, err := Open(path); err == nil {
		_ = s.Close()
		t.Fatal("a failing migration was accepted")
	}
	migrations[len(all)] = `CREATE INDEX jobs_half ON jobs(verb)`
	if s, err = Open(path); err != nil {
		t.Fatal("the next start must be able to run the migration again:", err)
	}
	defer func() { _ = s.Close() }()
	if v := version(t, s); v != len(migrations) {
		t.Fatal(v)
	}
}

// Supersedable once read jobs_app, backwards; its order must not depend on the index it uses.
func TestSupersedableKeepsItsOrderForEqualTimes(t *testing.T) {
	s, ctx := open(t), context.Background()
	clock := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return clock })
	for i := range 9 {
		clock = clock.Add(time.Duration(i%3/2) * time.Millisecond)
		if _, _, err := s.CreateJob(ctx, checkJob("laptop/one", NewKey())); err != nil {
			t.Fatal(err)
		}
	}
	want, err := listJobs(ctx, s.db, `app = 'driver' AND state = 'queued' ORDER BY app, created_at ASC, rowid DESC`)
	if err != nil || len(want) != 9 {
		t.Fatal(len(want), err)
	}
	got, err := s.Supersedable(ctx, "driver", "laptop/one", "")
	if err != nil || ids(got) != ids(want) {
		t.Fatalf("got %s, want %s (%v)", ids(got), ids(want), err)
	}
}

// recorder is a database connection that notes the queries run on it.
type recorder struct {
	driver.Conn
	queries *[]query
}

type query struct {
	sql  string
	args []any
}

func (r recorder) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rec := query{sql: q}
	for _, a := range args {
		rec.args = append(rec.args, a.Value)
	}
	*r.queries = append(*r.queries, rec)
	return r.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

type recording struct {
	drv     driver.Driver
	path    string
	queries *[]query
}

func (r recording) Connect(context.Context) (driver.Conn, error) {
	c, err := r.drv.Open(r.path)
	return recorder{c, r.queries}, err
}

func (r recording) Driver() driver.Driver { return r.drv }

// The queries run on every status, submit and start must not read the whole history: a scan also
// holds the only connection, so every other request waits for it.
func TestHotQueriesUseIndexes(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "eve.db"), context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var seen []query
	db := sql.OpenDB(recording{s.db.Driver(), path, &seen})
	defer func() { _ = db.Close() }()
	q := &Store{db: db, now: time.Now}
	list := func(f Filter) func() error { return func() error { _, err := q.List(ctx, f); return err } }
	for _, c := range []struct {
		name, index string
		sorts       bool // sorts only the few rows the index finds
		run         func() error
	}{
		{"latest jobs", "jobs_created", false, list(Filter{Limit: 20})},
		{"latest jobs of an app", "jobs_app", false, list(Filter{App: "driver", Limit: 20})},
		{"parked jobs", "jobs_state", true, list(Filter{State: api.StateProcessing, Limit: 100})},
		{"queued", "jobs_state", false, func() error { _, err := q.Queued(ctx); return err }},
		{"supersedable", "jobs_state", true, func() error { _, err := q.Supersedable(ctx, "driver", "laptop/one", "j"); return err }},
		{"unfinished", "jobs_unfinished", false, func() error { _, err := q.Unfinished(ctx); return err }},
		{"deliveries", "outbox_job", false, func() error { _, err := q.OutboxForJob(ctx, "j"); return err }},
	} {
		seen = nil
		if err := c.run(); err != nil || len(seen) != 1 {
			t.Fatal(c.name, len(seen), err)
		}
		p := plan(t, s.db, seen[0])
		if !strings.Contains(p, "USING INDEX "+c.index) || strings.Contains(p, "TEMP B-TREE") != c.sorts {
			t.Errorf("%s: want index %s, sort %v; got %s", c.name, c.index, c.sorts, p)
		}
	}
}

func plan(t *testing.T, db *sql.DB, q query) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+q.sql, q.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	return strings.Join(out, "; ")
}
