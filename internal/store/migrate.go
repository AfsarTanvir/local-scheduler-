package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrations change the database schema step by step. Each one runs once,
// in order. The database remembers how many have run in PRAGMA user_version.
//
// To change the schema, add a new entry at the end. Never edit an old one:
// existing databases have already run it.
var migrations = []string{
	// 1: jobs
	`CREATE TABLE jobs (
		id          TEXT PRIMARY KEY,
		spec        TEXT NOT NULL,    -- job.Spec as JSON
		enabled     INTEGER NOT NULL, -- 0 or 1
		running     INTEGER NOT NULL, -- 0 or 1
		next_run_at TEXT,             -- NULL when nothing is left to run
		last_run    TEXT,             -- job.Run as JSON
		created_at  TEXT NOT NULL
	);
	CREATE INDEX jobs_next_run_at ON jobs (next_run_at);`,

	// 2: run history. AUTOINCREMENT so ids are never reused after old runs
	// are deleted. ON DELETE CASCADE removes a job's runs with the job.
	`CREATE TABLE runs (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id      TEXT NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
		started_at  TEXT NOT NULL,
		finished_at TEXT,          -- NULL while running
		status      TEXT NOT NULL, -- running, success or failed
		output      TEXT NOT NULL DEFAULT '',
		error       TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX runs_job_id ON runs (job_id, id);`,

	// 3: times as INTEGER Unix milliseconds instead of fixed-width text.
	// SQLite cannot change a column's type, so both tables are copied into
	// new ones. ms() below turns "2026-10-03T12:00:00.123456789Z" into
	// 1791028800123. The index on next_run_at now holds only enabled jobs,
	// the only ones the scheduler looks for.
	`CREATE TABLE jobs_new (
		id          TEXT PRIMARY KEY,
		spec        TEXT NOT NULL,    -- job.Spec as JSON
		enabled     INTEGER NOT NULL, -- 0 or 1
		running     INTEGER NOT NULL, -- 0 or 1
		next_run_at INTEGER,          -- Unix ms; NULL when nothing is left to run
		last_run    TEXT,             -- job.Run as JSON
		created_at  INTEGER NOT NULL  -- Unix ms
	);
	INSERT INTO jobs_new SELECT id, spec, enabled, running,
		` + ms("next_run_at") + `, last_run, ` + ms("created_at") + ` FROM jobs;
	DROP TABLE jobs;
	ALTER TABLE jobs_new RENAME TO jobs;
	CREATE INDEX jobs_due ON jobs (next_run_at) WHERE enabled = 1;

	CREATE TABLE runs_new (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id      TEXT NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
		started_at  INTEGER NOT NULL, -- Unix ms
		finished_at INTEGER,          -- Unix ms; NULL while running
		status      TEXT NOT NULL,    -- running, success or failed
		output      TEXT NOT NULL DEFAULT '',
		error       TEXT NOT NULL DEFAULT ''
	);
	INSERT INTO runs_new SELECT id, job_id,
		` + ms("started_at") + `, ` + ms("finished_at") + `, status, output, error FROM runs;
	-- Keep the id counter, so ids of runs that were already deleted are never reused.
	-- The old counter is at least as high as any copied id.
	DELETE FROM sqlite_sequence WHERE name = 'runs_new';
	INSERT INTO sqlite_sequence (name, seq) SELECT 'runs_new', seq FROM sqlite_sequence WHERE name = 'runs';
	DROP TABLE runs;
	ALTER TABLE runs_new RENAME TO runs;
	CREATE INDEX runs_job ON runs (job_id, id);`,
}

// ms returns SQL that converts a time stored as text by migrations 1 and 2
// ("2006-01-02T15:04:05.000000000Z") to Unix milliseconds. NULL stays NULL.
func ms(col string) string {
	return `CAST(strftime('%s', substr(` + col + `, 1, 19)) AS INTEGER) * 1000 + CAST(substr(` + col + `, 21, 3) AS INTEGER)`
}

func migrate(db *sql.DB) error {
	ctx := context.Background()
	// One connection for the whole migration: PRAGMA foreign_keys applies
	// to a connection, and cannot change inside a transaction.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var version int
	if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this program (%d)", version, len(migrations))
	}
	if version == len(migrations) {
		return nil
	}

	// Copying a table means dropping the old one. With foreign keys on,
	// dropping jobs would delete every run (ON DELETE CASCADE). So they are
	// off while migrating, and checked by hand before each commit.
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`)

	for v := version; v < len(migrations); v++ {
		if err := runMigration(ctx, conn, v); err != nil {
			return err
		}
	}
	return nil
}

// runMigration runs migrations[v] and sets the schema version, in one transaction.
func runMigration(ctx context.Context, conn *sql.Conn, v int) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after Commit

	if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
		return fmt.Errorf("migration %d: %w", v+1, err)
	}
	var bad int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&bad); err != nil {
		return fmt.Errorf("migration %d: %w", v+1, err)
	}
	if bad > 0 {
		return fmt.Errorf("migration %d: %d rows point to rows that do not exist", v+1, bad)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
		return err
	}
	return tx.Commit()
}
