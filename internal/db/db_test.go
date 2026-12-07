package db_test

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"testing"

	"github.com/mononendev/gtd-review/internal/db"
	"github.com/mononendev/gtd-review/internal/db/dbtest"
	"github.com/mononendev/gtd-review/internal/db/migrations"
	"github.com/mononendev/gtd-review/internal/proposer"
)

// dbtest.New already migrated once; a second run must record each embedded migration exactly once.
func TestMigrateIdempotent(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(files) {
		t.Errorf("schema_migrations rows = %d, want %d", n, len(files))
	}
}

func TestMigrationVersionsUnique(t *testing.T) {
	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, f := range files {
		version, _, ok := strings.Cut(f, "_")
		if !ok {
			t.Fatalf("migration %s has no NNNN_ prefix", f)
		}
		if _, err := strconv.Atoi(version); err != nil {
			t.Fatalf("migration %s: prefix %q is not a number", f, version)
		}
		if other, dup := seen[version]; dup {
			t.Errorf("migrations %s and %s share version %s", other, f, version)
		}
		seen[version] = f
	}
}

// Stored proposals follow the strict contract: 0006 adds the "reply" key that older rows lack.
func TestMigrationAddsReplyToStoredProposals(t *testing.T) {
	pool := dbtest.NewFresh(t)
	ctx := context.Background()
	old := `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":null,"first_actions":[],"question":"q","reason":"r","related_note":null,"plan_dir":null,"assist":null}`
	var reviewID, withID, withoutID, overdueID int64
	if err := pool.QueryRow(ctx, `INSERT INTO reviews (kind) VALUES ('daily') RETURNING id`).Scan(&reviewID); err != nil {
		t.Fatal(err)
	}
	ins := func(js any, out *int64, kind ...string) {
		k := "inbox"
		if len(kind) > 0 {
			k = kind[0]
		}
		if err := pool.QueryRow(ctx, `INSERT INTO proposals (review_id, kind, proposal) VALUES ($1,$2,$3::jsonb) RETURNING id`, reviewID, k, js).Scan(out); err != nil {
			t.Fatal(err)
		}
	}
	ins(old, &withID)
	ins(nil, &withoutID)
	ins(`{"kind":"overdue"}`, &overdueID, "overdue")
	sqlText, err := fs.ReadFile(migrations.FS, "0006_proposal_reply.sql")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if _, err := pool.Exec(ctx, string(sqlText)); err != nil {
			t.Fatal(err)
		}
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT proposal FROM proposals WHERE id=$1`, withID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if _, err := proposer.ParseProposal(raw); err != nil {
		t.Errorf("stored proposal does not parse after the migration: %v\n%s", err, raw)
	}
	var overdue string
	if err := pool.QueryRow(ctx, `SELECT proposal::text FROM proposals WHERE id=$1`, overdueID).Scan(&overdue); err != nil || strings.Contains(overdue, "reply") {
		t.Errorf("overdue proposal changed: %s %v", overdue, err)
	}
	var isNull bool
	if err := pool.QueryRow(ctx, `SELECT proposal IS NULL FROM proposals WHERE id=$1`, withoutID).Scan(&isNull); err != nil || !isNull {
		t.Errorf("proposal without JSON changed: null=%v err=%v", isNull, err)
	}
}

// 0009 inserts the Vault links phase before brain dump: an open weekly review in brain dump (6) moves to 7, a closed
// one keeps its phase.
func TestMigrationMovesOpenBrainDumpToPhase7(t *testing.T) {
	pool := dbtest.NewFresh(t)
	ctx := context.Background()
	// Back to the 0008 phase range, as the database is before 0009.
	if _, err := pool.Exec(ctx, `alter table reviews drop constraint reviews_phase_check;
		alter table reviews add constraint reviews_phase_check check (phase between 1 and 6)`); err != nil {
		t.Fatal(err)
	}
	var openID, closedID int64
	if err := pool.QueryRow(ctx, `INSERT INTO reviews (kind, phase, ended_at, end_reason) VALUES ('weekly', 6, now(), 'done') RETURNING id`).Scan(&closedID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO reviews (kind, phase) VALUES ('weekly', 6) RETURNING id`).Scan(&openID); err != nil {
		t.Fatal(err)
	}
	sqlText, err := fs.ReadFile(migrations.FS, "0009_vault_links.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sqlText)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]int{openID: 7, closedID: 6} {
		var phase int
		if err := pool.QueryRow(ctx, `SELECT phase FROM reviews WHERE id=$1`, id).Scan(&phase); err != nil || phase != want {
			t.Errorf("review %d phase = %d, want %d (err %v)", id, phase, want, err)
		}
	}
}
