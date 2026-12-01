package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/scottlaird/roz/internal/schema"
)

// objectSQL is every table, index and trigger a database holds, keyed by
// name and normalised so formatting differences do not register as drift.
func objectSQL(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()

	rows, err := db.Query(`SELECT type, name, sql FROM sqlite_schema
	                       WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("reading sqlite_schema: %v", err)
	}
	defer rows.Close()

	objects := make(map[string]string)
	for rows.Next() {
		var kind, name, ddl string
		if err := rows.Scan(&kind, &name, &ddl); err != nil {
			t.Fatalf("scanning sqlite_schema: %v", err)
		}
		objects[kind+" "+name] = normaliseSQL(ddl)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading sqlite_schema: %v", err)
	}
	return objects
}

var (
	lineComment = regexp.MustCompile(`--[^\n]*`)
	runOfSpace  = regexp.MustCompile(`\s+`)
	spaceAround = regexp.MustCompile(`\s*([(),])\s*`)
)

// normaliseSQL strips what does not change meaning: comments, line breaks,
// spacing around punctuation, and identifier quoting. What survives is close
// enough to compare, and still catches a differing CHECK or default.
//
// Quotes have to go because ALTER TABLE ... RENAME TO writes the new name
// quoted, so a rebuilt table is stored as CREATE TABLE "pr" while schema.sql
// says CREATE TABLE pr. Double quotes only ever delimit identifiers here;
// string literals in this schema use single quotes.
func normaliseSQL(ddl string) string {
	ddl = lineComment.ReplaceAllString(ddl, " ")
	ddl = strings.ReplaceAll(ddl, `"`, "")
	ddl = runOfSpace.ReplaceAllString(ddl, " ")
	ddl = spaceAround.ReplaceAllString(ddl, "$1")
	return strings.TrimSpace(ddl)
}

// applyDocumentedSchema builds a database straight from schema.sql, the file
// nothing else executes.
func applyDocumentedSchema(t *testing.T) *sql.DB {
	t.Helper()

	path := filepath.Join(t.TempDir(), "documented.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(schema.SQL); err != nil {
		t.Fatalf("schema.sql does not apply: %v", err)
	}
	return db
}

// applyMigrations builds a database the way the store does.
func applyMigrations(t *testing.T) *sql.DB {
	t.Helper()

	path := filepath.Join(t.TempDir(), "migrated.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, _, err := migrate(context.Background(), db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}
	return db
}

// TestSchemaMatchesMigrations is what lets schema.sql stay hand-written. It
// is documentation, so nothing would otherwise notice it going stale.
func TestSchemaMatchesMigrations(t *testing.T) {
	documented := objectSQL(t, applyDocumentedSchema(t))
	migrated := objectSQL(t, applyMigrations(t))

	for name, want := range documented {
		got, ok := migrated[name]
		if !ok {
			t.Errorf("%s is in schema.sql but no migration creates it", name)
			continue
		}
		if got != want {
			t.Errorf("%s differs.\nschema.sql:  %s\nmigrations:  %s", name, want, got)
		}
	}
	for name := range migrated {
		if _, ok := documented[name]; !ok {
			t.Errorf("%s is created by a migration but missing from schema.sql", name)
		}
	}
}

// TestSeededPipelines compares the pipelines and their steps, for the same
// reason as the vocabulary below: they are rows, so the schema comparison
// cannot see them, and a pipeline whose steps drift from the migration would
// instantiate the wrong chain with nothing to say so.
func TestSeededPipelines(t *testing.T) {
	documented := pipelineRows(t, applyDocumentedSchema(t))
	migrated := pipelineRows(t, applyMigrations(t))

	if len(documented) == 0 {
		t.Fatal("schema.sql seeds no pipelines")
	}
	compareSeeded(t, "pipeline", documented, migrated)
}

// pipelineRows reads the pipelines as comparable text, steps included, keyed
// by name.
func pipelineRows(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()

	steps := map[string]string{}
	stepRows, err := db.Query("SELECT pipeline, verb FROM pipeline_step ORDER BY pipeline, position")
	if err != nil {
		t.Fatalf("reading pipeline steps: %v", err)
	}
	defer stepRows.Close()
	for stepRows.Next() {
		var name, verb string
		if err := stepRows.Scan(&name, &verb); err != nil {
			t.Fatalf("scanning a step: %v", err)
		}
		steps[name] += " " + verb
	}
	if err := stepRows.Err(); err != nil {
		t.Fatalf("reading pipeline steps: %v", err)
	}

	rows, err := db.Query("SELECT n, name, label, active, description FROM action_pipeline")
	if err != nil {
		t.Fatalf("reading pipelines: %v", err)
	}
	defer rows.Close()

	pipelines := map[string]string{}
	for rows.Next() {
		var n, active int
		var name, label, description string
		if err := rows.Scan(&n, &name, &label, &active, &description); err != nil {
			t.Fatalf("scanning a pipeline: %v", err)
		}
		pipelines[name] = fmt.Sprintf("%d|%s|%d|%s|%s", n, label, active, description, steps[name])
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading pipelines: %v", err)
	}
	return pipelines
}

// TestSeededConfig: the config row is seeded rather than created by init, so
// that no reader has to handle its absence. That only holds if both ways of
// building a database produce it, and produce the same one.
//
// The timestamps are left out because they are stamped from the clock as the
// migration runs, so the two databases legitimately disagree about them.
func TestSeededConfig(t *testing.T) {
	documented := configRows(t, applyDocumentedSchema(t))
	migrated := configRows(t, applyMigrations(t))

	if len(documented) != 1 {
		t.Fatalf("schema.sql seeds %d config rows, want exactly 1", len(documented))
	}
	compareSeeded(t, "config", documented, migrated)
}

func configRows(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()

	rows, err := db.Query("SELECT id, owner, jira_base_url, jira_prefixes FROM config")
	if err != nil {
		t.Fatalf("reading config: %v", err)
	}
	defer rows.Close()

	seeded := map[string]string{}
	for rows.Next() {
		var id, owner, base, prefixes string
		if err := rows.Scan(&id, &owner, &base, &prefixes); err != nil {
			t.Fatalf("scanning config: %v", err)
		}
		seeded[id] = fmt.Sprintf("owner=%q base=%q prefixes=%s", owner, base, prefixes)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading config: %v", err)
	}
	return seeded
}

// compareSeeded reports seeded rows that differ, are missing, or are extra.
func compareSeeded(t *testing.T, what string, documented, migrated map[string]string) {
	t.Helper()

	if len(documented) != len(migrated) {
		t.Fatalf("schema.sql seeds %d %ss, the migrations seed %d",
			len(documented), what, len(migrated))
	}
	for key, want := range documented {
		got, ok := migrated[key]
		if !ok {
			t.Errorf("%s %q is in schema.sql but no migration seeds it", what, key)
			continue
		}
		if got != want {
			t.Errorf("%s %q differs.\nschema.sql:  %s\nmigrations:  %s", what, key, want, got)
		}
	}
	for key := range migrated {
		if _, ok := documented[key]; !ok {
			t.Errorf("%s %q is seeded by a migration but missing from schema.sql", what, key)
		}
	}
}

// TestSeededVocabulary compares the verb rows, which sqlite_schema does not
// carry and TestSchemaMatchesMigrations therefore cannot see.
//
// The vocabulary is data, but it is data schema.sql describes, and content in
// that file is only worth having if something checks it. Without this, the
// verbs could drift from the migration and nothing would say so.
func TestSeededVocabulary(t *testing.T) {
	documented := verbRows(t, applyDocumentedSchema(t))
	migrated := verbRows(t, applyMigrations(t))

	if len(documented) == 0 {
		t.Fatal("schema.sql seeds no verbs")
	}
	compareSeeded(t, "verb", documented, migrated)
}

// verbRows reads the vocabulary as comparable text, keyed by verb.
func verbRows(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()

	rows, err := db.Query(`SELECT verb, label, closes, coalesce(predicate_key, ''),
	                              rank_class, requires_pr, starts_pipeline, active, description
	                       FROM actionverb`)
	if err != nil {
		t.Fatalf("reading the vocabulary: %v", err)
	}
	defer rows.Close()

	verbs := map[string]string{}
	for rows.Next() {
		var verb, label, closes, key, rank, description string
		var requiresPR, startsPipeline, active int
		if err := rows.Scan(&verb, &label, &closes, &key, &rank,
			&requiresPR, &startsPipeline, &active, &description); err != nil {
			t.Fatalf("scanning a verb: %v", err)
		}
		verbs[verb] = fmt.Sprintf("%s|%s|%s|%s|%d|%d|%d|%s",
			label, closes, key, rank, requiresPR, startsPipeline, active, description)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the vocabulary: %v", err)
	}
	return verbs
}

// TestSeededViews compares the view rows, which sqlite_schema does not carry
// and TestSchemaMatchesMigrations therefore cannot see.
//
// The same bargain as the verbs and the pipelines: these are data, but they
// are data schema.sql describes, and content in that file is only worth having
// if something checks it.
func TestSeededViews(t *testing.T) {
	documented := viewRows(t, applyDocumentedSchema(t))
	migrated := viewRows(t, applyMigrations(t))

	if len(documented) == 0 {
		t.Fatal("schema.sql seeds no views")
	}
	compareSeeded(t, "view", documented, migrated)
}

// viewRows reads the seeded views as comparable text, keyed by name.
func viewRows(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()

	rows, err := db.Query("SELECT name, entity, filter, sort, fields, description FROM view")
	if err != nil {
		t.Fatalf("reading the views: %v", err)
	}
	defer rows.Close()

	views := map[string]string{}
	for rows.Next() {
		var name, entity, filter, sort, fields, description string
		if err := rows.Scan(&name, &entity, &filter, &sort, &fields, &description); err != nil {
			t.Fatalf("scanning a view: %v", err)
		}
		views[name] = fmt.Sprintf("%s|%s|%s|%s|%s", entity, filter, sort, fields, description)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the views: %v", err)
	}
	return views
}

func TestMigrationsAreWellFormed(t *testing.T) {
	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("no migrations are embedded")
	}

	for i, m := range migrations {
		if m.Version < 1 {
			t.Errorf("%s has version %d; versions start at 1", m.Name, m.Version)
		}
		if i > 0 && m.Version <= migrations[i-1].Version {
			t.Errorf("%s (%d) does not come after %s (%d)",
				m.Name, m.Version, migrations[i-1].Name, migrations[i-1].Version)
		}
		if strings.TrimSpace(m.SQL) == "" {
			t.Errorf("%s is empty", m.Name)
		}
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	from, to, err := migrate(ctx, db)
	if err != nil {
		t.Fatalf("first migrate() returned error: %v", err)
	}
	if from != 0 {
		t.Errorf("first migrate() started at %d, want 0", from)
	}

	again, stillTo, err := migrate(ctx, db)
	if err != nil {
		t.Fatalf("second migrate() returned error: %v", err)
	}
	if again != to || stillTo != to {
		t.Errorf("second migrate() went %d → %d, want %d → %d", again, stillTo, to, to)
	}
}

func TestMigrateRefusesANewerDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	if _, _, err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	latest, err := LatestSchemaVersion()
	if err != nil {
		t.Fatalf("LatestSchemaVersion() returned error: %v", err)
	}
	// A migration from a newer build, recorded as having run here.
	_, err = db.Exec("INSERT INTO applied_migration (version, name, applied_at) VALUES (?, ?, ?)",
		latest+1, "9999_from_the_future.sql", "2027-01-01T00:00:00.000Z")
	if err != nil {
		t.Fatalf("recording the future migration: %v", err)
	}

	_, _, err = migrate(ctx, db)
	if err == nil {
		t.Fatal("migrate() on a newer database returned nil, want an error")
	}
	if !strings.Contains(err.Error(), "does not have") {
		t.Errorf("error = %v, want it to say the build is behind", err)
	}
}

// TestApplyMigrationRunsArbitrarySQL exercises the path a second migration
// will take, which the single embedded migration cannot reach on its own.
func TestApplyMigrationRunsArbitrarySQL(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	if _, to, err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	} else {
		next := schema.Migration{
			Version: to + 1,
			Name:    "test_add_column.sql",
			SQL:     "ALTER TABLE project ADD COLUMN scratch TEXT;",
		}
		if err := applyMigration(ctx, db, next); err != nil {
			t.Fatalf("applyMigration() returned error: %v", err)
		}
		if got, _ := userVersion(db); got != next.Version {
			t.Errorf("user_version = %d, want %d", got, next.Version)
		}
	}

	if _, err := db.Exec("SELECT scratch FROM project"); err != nil {
		t.Errorf("the added column is not queryable: %v", err)
	}
}

// TestFailedMigrationLeavesVersionAlone is the property that makes a partial
// migration impossible: the version moves inside the same transaction.
func TestFailedMigrationLeavesVersionAlone(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	_, to, err := migrate(ctx, db)
	if err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	// The first statement succeeds and the second does not.
	broken := schema.Migration{
		Version: to + 1,
		Name:    "test_broken.sql",
		SQL: `ALTER TABLE project ADD COLUMN scratch TEXT;
		      ALTER TABLE nonexistent ADD COLUMN oops TEXT;`,
	}
	if err := applyMigration(ctx, db, broken); err == nil {
		t.Fatal("applyMigration() on broken SQL returned nil, want an error")
	}

	if got, _ := userVersion(db); got != to {
		t.Errorf("user_version = %d after a failed migration, want %d", got, to)
	}
	if _, err := db.Exec("SELECT scratch FROM project"); err == nil {
		t.Error("the first statement survived a failed migration, want the whole thing rolled back")
	}
}

// TestRebuildMigrationPreservesData runs the first real table rebuild against
// a database that already holds pull requests.
//
// Rebuilding is SQLite's only way to add a foreign key, and it is the step
// most likely to lose rows quietly, so this stops at version 1, puts data in,
// and then migrates the rest of the way.
func TestRebuildMigrationPreservesData(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}
	if len(migrations) < 2 {
		t.Skip("no rebuild migration yet")
	}
	if err := ensureBookkeeping(ctx, db); err != nil {
		t.Fatalf("ensureBookkeeping() returned error: %v", err)
	}
	if err := applyMigration(ctx, db, migrations[0]); err != nil {
		t.Fatalf("applying %s: %v", migrations[0].Name, err)
	}

	// A base pull request and one stacked on it, so the self-reference is
	// exercised as well as the row copy.
	const at = "2026-08-09T12:00:00.000Z"
	for _, insert := range []string{
		`INSERT INTO pr (id, repo, number, title, tracked_since)
		 VALUES ('owner/repo#1', 'owner/repo', 1, 'base', '` + at + `')`,
		`INSERT INTO pr (id, repo, number, title, stacked_on, tracked_since)
		 VALUES ('owner/repo#2', 'owner/repo', 2, 'stacked', 'owner/repo#1', '` + at + `')`,
	} {
		if _, err := db.Exec(insert); err != nil {
			t.Fatalf("seeding a pull request: %v", err)
		}
	}

	if _, _, err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	var count int
	if err := db.QueryRow("SELECT count(*) FROM pr").Scan(&count); err != nil {
		t.Fatalf("counting pull requests: %v", err)
	}
	if count != 2 {
		t.Errorf("%d pull requests survived the rebuild, want 2", count)
	}

	var stackedOn, title string
	err = db.QueryRow("SELECT stacked_on, title FROM pr WHERE id = 'owner/repo#2'").Scan(&stackedOn, &title)
	if err != nil {
		t.Fatalf("reading the stacked pull request: %v", err)
	}
	if stackedOn != "owner/repo#1" || title != "stacked" {
		t.Errorf("stacked pull request = %q / %q, want owner/repo#1 / stacked", stackedOn, title)
	}

	// The repository the pull requests named was backfilled, or the new
	// foreign key would have had nothing to point at.
	var owner, name string
	if err := db.QueryRow("SELECT owner, name FROM github_repo WHERE id = 'owner/repo'").Scan(&owner, &name); err != nil {
		t.Fatalf("the repository was not backfilled: %v", err)
	}
	if owner != "owner" || name != "repo" {
		t.Errorf("backfilled repository = %q / %q, want owner / repo", owner, name)
	}

	// And the constraint is live afterwards.
	_, err = db.Exec(`INSERT INTO pr (id, repo, number, tracked_since)
	                  VALUES ('other/repo#1', 'other/repo', 1, '` + at + `')`)
	if err == nil {
		t.Error("a pull request in an untracked repository was accepted after the rebuild")
	}
}

// TestRebuildMigrationRejectsUnsplittableRepo covers the case the backfill
// deliberately does not guess at: a repository name with no owner cannot
// become an owner/name key, so the migration fails rather than inventing one.
func TestRebuildMigrationRejectsUnsplittableRepo(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}
	if len(migrations) < 2 {
		t.Skip("no rebuild migration yet")
	}
	if err := ensureBookkeeping(ctx, db); err != nil {
		t.Fatalf("ensureBookkeeping() returned error: %v", err)
	}
	if err := applyMigration(ctx, db, migrations[0]); err != nil {
		t.Fatalf("applying %s: %v", migrations[0].Name, err)
	}

	_, err = db.Exec(`INSERT INTO pr (id, repo, number, tracked_since)
	                  VALUES ('bare#1', 'bare', 1, '2026-08-09T12:00:00.000Z')`)
	if err != nil {
		t.Fatalf("seeding a bare-named pull request: %v", err)
	}

	if err := applyMigration(ctx, db, migrations[1]); err == nil {
		t.Fatal("the migration accepted a repository it could not split, want an error")
	}

	// And it left the database where it was rather than half rebuilt.
	if got, _ := userVersion(db); got != migrations[0].Version {
		t.Errorf("user_version = %d after a failed migration, want %d", got, migrations[0].Version)
	}
}

// TestOutOfOrderMigrationIsStillApplied is the reason the record exists.
//
// Two branches each adding a migration can land in the other order, leaving a
// migration numbered below one already applied. Under a single cursor it
// would be passed over and never noticed; the record makes it pending.
func TestOutOfOrderMigrationIsStillApplied(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	_, to, err := migrate(ctx, db)
	if err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	// A migration numbered below the newest, as though it had been written on
	// a branch that landed second.
	late := schema.Migration{
		Version: to + 1,
		Name:    "late.sql",
		SQL:     "ALTER TABLE project ADD COLUMN late_arrival TEXT;",
	}
	if err := applyMigration(ctx, db, late); err != nil {
		t.Fatalf("applying the later migration: %v", err)
	}

	overtaken := schema.Migration{
		Version: to, // already passed by user_version, but never applied
		Name:    "overtaken.sql",
		SQL:     "ALTER TABLE project ADD COLUMN overtaken TEXT;",
	}
	if err := db.QueryRow("SELECT 1 FROM applied_migration WHERE version = ?", overtaken.Version).
		Scan(new(int)); err != nil {
		t.Fatalf("the base migration is not recorded: %v", err)
	}

	// The record says it ran, so it is not pending. Remove the row to stand
	// in for a migration that never ran despite a higher number existing.
	if _, err := db.Exec("DELETE FROM applied_migration WHERE version = ?", overtaken.Version); err != nil {
		t.Fatalf("clearing the record: %v", err)
	}

	pending, err := PendingMigrations(ctx, db)
	if err != nil {
		t.Fatalf("PendingMigrations() returned error: %v", err)
	}
	var found bool
	for _, m := range pending {
		if m.Version == overtaken.Version {
			found = true
		}
	}
	if !found {
		t.Errorf("a migration below the highest applied is not pending; it would be skipped")
	}
}

// TestBackfillFromUserVersion covers a database written before the record
// existed: what it already ran is inferred from the cursor it did keep.
func TestBackfillFromUserVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}

	// Apply the first two the way the old runner did: the SQL and the cursor,
	// and no record.
	for _, m := range migrations[:2] {
		if _, err := db.Exec(m.SQL); err != nil {
			t.Fatalf("applying %s: %v", m.Name, err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version = " + strconv.Itoa(migrations[1].Version)); err != nil {
		t.Fatalf("setting user_version: %v", err)
	}

	if _, _, err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate() on a pre-record database returned error: %v", err)
	}

	applied, err := appliedVersions(ctx, db)
	if err != nil {
		t.Fatalf("appliedVersions() returned error: %v", err)
	}
	for _, m := range migrations {
		if !applied[m.Version] {
			t.Errorf("%s is not recorded as applied", m.Name)
		}
	}

	// The backfilled rows say where they came from, so the record does not
	// pretend to know when they ran.
	var note string
	if err := db.QueryRow("SELECT applied_at FROM applied_migration WHERE version = ?",
		migrations[0].Version).Scan(&note); err != nil {
		t.Fatalf("reading the backfilled row: %v", err)
	}
	if !strings.Contains(note, "backfilled") {
		t.Errorf("backfilled row says %q, want it marked as such", note)
	}
}

// TestMigrateStampsEachVersion checks the version is set inside the same
// transaction as the migration, so a database is never at a version whose
// migration did not fully apply.
func TestMigrateStampsEachVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	if _, to, err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	} else {
		got, err := userVersion(db)
		if err != nil {
			t.Fatalf("userVersion() returned error: %v", err)
		}
		if got != to {
			t.Errorf("user_version = %d after migrating to %d", got, to)
		}
	}
}

// TestSchemaState: a long-running process compares two readings, so what
// matters is that a fresh database reports what this build carries and that
// the value moves when the record does.
func TestSchemaState(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}
	latest, err := LatestSchemaVersion()
	if err != nil {
		t.Fatalf("LatestSchemaVersion() returned error: %v", err)
	}

	state, err := st.SchemaState(ctx)
	if err != nil {
		t.Fatalf("SchemaState() returned error: %v", err)
	}
	if state.Applied != len(migrations) {
		t.Errorf("applied = %d, want %d", state.Applied, len(migrations))
	}
	if state.Highest != latest {
		t.Errorf("highest = %d, want %d", state.Highest, latest)
	}

	// Out of order on purpose: a migration numbered below one already applied
	// is the case applied_migration exists for, and the top number does not
	// move for it.
	if _, err := st.db.ExecContext(ctx,
		"INSERT INTO applied_migration (version, name, applied_at) VALUES (?, '0000_earlier.sql', '')",
		0); err != nil {
		t.Fatalf("recording a migration: %v", err)
	}

	moved, err := st.SchemaState(ctx)
	if err != nil {
		t.Fatalf("SchemaState() returned error: %v", err)
	}
	if moved == state {
		t.Errorf("state = %s unchanged, want it to move when the record does", moved)
	}
	if moved.Highest != state.Highest {
		t.Errorf("highest = %d, want it unmoved at %d: this is why Applied is counted too",
			moved.Highest, state.Highest)
	}
}

// TestTrackerMigrationCarriesJiraData: 0016 moves jira_issue into
// tracker_issue, and it runs against databases that already hold real Jira
// rows. Everything has to arrive: the issues, the links — including an issue
// two projects share — and the log entries that name them.
func TestTrackerMigrationCarriesJiraData(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roz.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer db.Close()

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}
	if err := ensureBookkeeping(ctx, db); err != nil {
		t.Fatalf("ensureBookkeeping() returned error: %v", err)
	}

	// Stop just before the migration under test, so the old tables exist.
	const target = 16
	var before []schema.Migration
	for _, m := range migrations {
		if m.Version < target {
			before = append(before, m)
		}
	}
	if len(before)+1 != len(migrations) {
		t.Skipf("expected %d to be the newest migration", target)
	}
	for _, m := range before {
		if err := applyMigration(ctx, db, m); err != nil {
			t.Fatalf("applying %s: %v", m.Name, err)
		}
	}

	const at = "2026-08-11T12:00:00.000Z"
	for _, insert := range []string{
		`INSERT INTO project (id, kind, n, title, status, created_at, updated_at)
		 VALUES ('ROZ1', 'ROZ', 1, 'Scale up', 'active', '` + at + `', '` + at + `')`,
		`INSERT INTO project (id, kind, n, title, status, created_at, updated_at)
		 VALUES ('ROZ2', 'ROZ', 2, 'Scale down', 'active', '` + at + `', '` + at + `')`,
		`INSERT INTO jira_issue (id, summary, status, sprint, assignee, created_at, updated_at)
		 VALUES ('CDSS-1744', 'Allow scaling up', 'In Progress', 'Sprint 42', 'scott', '` + at + `', '` + at + `')`,
		`INSERT INTO jira_issue (id, summary, created_at, updated_at)
		 VALUES ('CDSS-1801', 'Allow scaling down', '` + at + `', '` + at + `')`,
		`INSERT INTO project_jira (project_id, issue_id, created_at) VALUES ('ROZ1', 'CDSS-1744', '` + at + `')`,
		`INSERT INTO project_jira (project_id, issue_id, created_at) VALUES ('ROZ1', 'CDSS-1801', '` + at + `')`,
		// The same issue on a second project: two projects watching one epic.
		`INSERT INTO project_jira (project_id, issue_id, created_at) VALUES ('ROZ2', 'CDSS-1744', '` + at + `')`,
		`INSERT INTO event (at, correlation, actor, kind, subject_type, subject_id, field, new_value)
		 VALUES ('` + at + `', 'c1', 'sync:jira-manual', 'changed', 'jira_issue', 'CDSS-1744', 'status', 'In Progress')`,
	} {
		if _, err := db.Exec(insert); err != nil {
			t.Fatalf("seeding: %v", err)
		}
	}

	if _, _, err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	var tracker, key, iteration string
	err = db.QueryRow(
		"SELECT tracker, key, iteration FROM tracker_issue WHERE id = 'jira:CDSS-1744'").
		Scan(&tracker, &key, &iteration)
	if err != nil {
		t.Fatalf("reading the migrated issue: %v", err)
	}
	if tracker != TrackerJira || key != "CDSS-1744" {
		t.Errorf("issue identity = %q / %q, want jira / CDSS-1744", tracker, key)
	}
	// sprint became iteration: the same field under a name that fits both
	// trackers, and the value has to come with it.
	if iteration != "Sprint 42" {
		t.Errorf("iteration = %q, want Sprint 42", iteration)
	}

	for _, tc := range []struct {
		what  string
		query string
		want  int
	}{
		{"issues", "SELECT count(*) FROM tracker_issue", 2},
		{"links", "SELECT count(*) FROM project_tracker_issue", 3},
		{"links for the shared issue", "SELECT count(*) FROM project_tracker_issue WHERE issue_id = 'jira:CDSS-1744'", 2},
		{"retargeted events", "SELECT count(*) FROM event WHERE subject_type = 'tracker_issue' AND subject_id = 'jira:CDSS-1744'", 1},
		{"events left behind", "SELECT count(*) FROM event WHERE subject_type = 'jira_issue'", 0},
		{"old tables", "SELECT count(*) FROM sqlite_master WHERE name IN ('jira_issue','project_jira')", 0},
	} {
		var got int
		if err := db.QueryRow(tc.query).Scan(&got); err != nil {
			t.Fatalf("counting %s: %v", tc.what, err)
		}
		if got != tc.want {
			t.Errorf("%s = %d, want %d", tc.what, got, tc.want)
		}
	}
}

// TestAnnounceCountIsBackfilled covers the data half of 0039, which
// TestSchemaMatchesMigrations cannot see: it compares schema, and a DEFAULT of
// zero is right for a new row and wrong for every pull request already frozen
// by an announcement. Left at zero, the next chase on one of those would read
// as a first telling.
func TestAnnounceCountIsBackfilled(t *testing.T) {
	db := applyMigrationsBefore(t, 39)

	// One announced before the column existed, and one never announced.
	_, err := db.Exec(`
		INSERT INTO github_repo (id, owner, name, tracked_since)
		VALUES ('owner/repo', 'owner', 'repo', '2026-08-01T00:00:00.000Z');
		INSERT INTO pr (id, repo, number, title, tracked_since, announced_at)
		VALUES ('owner/repo#1', 'owner/repo', 1, 'told', '2026-08-01T00:00:00.000Z',
		        '2026-08-02T00:00:00.000Z');
		INSERT INTO pr (id, repo, number, title, tracked_since)
		VALUES ('owner/repo#2', 'owner/repo', 2, 'never told', '2026-08-01T00:00:00.000Z')`)
	if err != nil {
		t.Fatalf("seeding pull requests from before the column: %v", err)
	}

	if _, _, err := migrate(context.Background(), db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	for id, want := range map[string]int{"owner/repo#1": 1, "owner/repo#2": 0} {
		var got int
		if err := db.QueryRow("SELECT announce_count FROM pr WHERE id = ?", id).Scan(&got); err != nil {
			t.Fatalf("reading announce_count for %s: %v", id, err)
		}
		if got != want {
			t.Errorf("%s announce_count = %d, want %d", id, got, want)
		}
	}
}

// applyMigrationsBefore builds a database as it stood before a given
// migration, so a data migration can be run against rows that predate it.
//
// It writes the bookkeeping the same way migrate does, so migrate itself picks
// up from there rather than trying to apply what is already applied.
func applyMigrationsBefore(t *testing.T, version int) *sql.DB {
	t.Helper()
	ctx := context.Background()

	path := filepath.Join(t.TempDir(), "partial.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatalf("Migrations() returned error: %v", err)
	}
	if err := ensureBookkeeping(ctx, db); err != nil {
		t.Fatalf("ensureBookkeeping() returned error: %v", err)
	}
	var reached bool
	for _, m := range migrations {
		if m.Version >= version {
			reached = true
			break
		}
		if err := applyMigration(ctx, db, m); err != nil {
			t.Fatalf("applying %s: %v", m.Name, err)
		}
	}
	if !reached {
		t.Fatalf("no migration at or after %d; this test is about one that exists", version)
	}
	return db
}

// TestLinearMigrationKeepsEveryIssueAndLink: 0044 rebuilds tracker_issue to
// widen its CHECK, and three tables point at it. Every issue and every link
// has to come through unchanged, and the foreign keys have to hold after.
func TestLinearMigrationKeepsEveryIssueAndLink(t *testing.T) {
	db := applyMigrationsBefore(t, 44)
	at := "2026-08-01T00:00:00.000Z"

	for _, insert := range []string{
		`INSERT INTO project (id, kind, n, title, status, created_at, updated_at)
		 VALUES ('ROZ1', 'ROZ', 1, 'Scale up', 'active', '` + at + `', '` + at + `')`,
		`INSERT INTO action (id, kind, n, title, verb, state, created_at, updated_at)
		 VALUES ('NA1', 'NA', 1, 'Wait for it', 'write', 'ready', '` + at + `', '` + at + `')`,
		`INSERT INTO github_repo (id, owner, name, tracked_since)
		 VALUES ('owner/repo', 'owner', 'repo', '` + at + `')`,
		`INSERT INTO pr (id, repo, number, title, tracked_since)
		 VALUES ('owner/repo#1', 'owner/repo', 1, 'the fix', '` + at + `')`,
		`INSERT INTO tracker_issue (id, tracker, key, summary, status, iteration, assignee,
		                           synced_at, created_at, updated_at, closed_at)
		 VALUES ('jira:ABC-12', 'jira', 'ABC-12', 'Allow scaling up', 'Done', 'Sprint 42', 'pat',
		         '` + at + `', '` + at + `', '` + at + `', '` + at + `')`,
		`INSERT INTO tracker_issue (id, tracker, key, created_at, updated_at)
		 VALUES ('github:owner/repo#7', 'github', 'owner/repo#7', '` + at + `', '` + at + `')`,
		`INSERT INTO project_tracker_issue (project_id, issue_id, created_at)
		 VALUES ('ROZ1', 'jira:ABC-12', '` + at + `')`,
		`INSERT INTO action_tracker_issue (action_id, issue_id, created_at)
		 VALUES ('NA1', 'github:owner/repo#7', '` + at + `')`,
		`INSERT INTO pr_tracker_issue (pr_id, issue_id, source, created_at)
		 VALUES ('owner/repo#1', 'jira:ABC-12', 'github', '` + at + `')`,
	} {
		if _, err := db.Exec(insert); err != nil {
			t.Fatalf("seeding: %v", err)
		}
	}

	dump := func(query string) string {
		t.Helper()
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		var b strings.Builder
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
			fmt.Fprintln(&b, values...)
		}
		return b.String()
	}
	queries := []string{
		"SELECT * FROM tracker_issue ORDER BY id",
		"SELECT * FROM project_tracker_issue ORDER BY project_id, issue_id",
		"SELECT * FROM action_tracker_issue ORDER BY action_id",
		"SELECT * FROM pr_tracker_issue ORDER BY pr_id, issue_id",
	}
	before := make([]string, len(queries))
	for i, q := range queries {
		before[i] = dump(q)
	}

	if _, _, err := migrate(context.Background(), db); err != nil {
		t.Fatalf("migrate() returned error: %v", err)
	}

	for i, q := range queries {
		if got := dump(q); got != before[i] {
			t.Errorf("%s changed.\nbefore: %s\nafter:  %s", q, before[i], got)
		}
	}
	if fk := dump("PRAGMA foreign_key_check"); fk != "" {
		t.Errorf("foreign key violations after the migration:\n%s", fk)
	}
	if _, err := db.Exec(`INSERT INTO tracker_issue (id, tracker, key, created_at, updated_at)
		VALUES ('linear:ENG-1', 'linear', 'ENG-1', '` + at + `', '` + at + `')`); err != nil {
		t.Errorf("a linear issue was refused after the migration: %v", err)
	}
	var workspace string
	if err := db.QueryRow("SELECT linear_workspace FROM config").Scan(&workspace); err != nil {
		t.Fatalf("reading config.linear_workspace: %v", err)
	}
	if workspace != "" {
		t.Errorf("linear_workspace = %q, want empty", workspace)
	}
}
