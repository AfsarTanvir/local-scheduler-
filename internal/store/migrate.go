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

	// 4: the caller's own name for a job. Optional; unique when set (SQLite
	// allows many NULLs in a UNIQUE index). The index also serves lookups by code.
	`ALTER TABLE jobs ADD COLUMN code TEXT;
	CREATE UNIQUE INDEX jobs_code ON jobs (code);`,

	// 5: applications and their API keys. Every job belongs to one
	// application; jobs made before this belong to the built-in "default"
	// application (id 1), which is also where the admin key and keyless
	// local-dev requests put their jobs. Codes are unique per application.
	// jobs is copied because SQLite cannot add a NOT NULL column with
	// REFERENCES to an existing table.
	`CREATE TABLE applications (
		id         INTEGER PRIMARY KEY,
		name       TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL -- Unix ms
	);
	INSERT INTO applications (id, name, created_at)
		VALUES (1, 'default', CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER));
	CREATE TABLE api_keys (
		id             INTEGER PRIMARY KEY,
		application_id INTEGER NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
		prefix         TEXT NOT NULL UNIQUE, -- start of the key: shown in lists, used to find it
		hash           BLOB NOT NULL,        -- SHA-256 of the whole key; the key itself is never stored
		label          TEXT NOT NULL DEFAULT '',
		created_at     INTEGER NOT NULL,
		last_used_at   INTEGER,              -- written at most once a minute per key
		revoked_at     INTEGER
	);
	CREATE INDEX api_keys_app ON api_keys (application_id);
	CREATE TABLE jobs_new (
		id             TEXT PRIMARY KEY,
		application_id INTEGER NOT NULL DEFAULT 1 REFERENCES applications (id) ON DELETE CASCADE,
		code           TEXT,
		spec           TEXT NOT NULL,
		enabled        INTEGER NOT NULL,
		running        INTEGER NOT NULL,
		next_run_at    INTEGER,
		last_run       TEXT,
		created_at     INTEGER NOT NULL
	);
	INSERT INTO jobs_new (id, application_id, code, spec, enabled, running, next_run_at, last_run, created_at)
		SELECT id, 1, code, spec, enabled, running, next_run_at, last_run, created_at FROM jobs;
	DROP TABLE jobs;
	ALTER TABLE jobs_new RENAME TO jobs;
	CREATE UNIQUE INDEX jobs_app_code ON jobs (application_id, code); -- by code; list by app
	CREATE INDEX jobs_due ON jobs (next_run_at) WHERE enabled = 1;`,

	// 6: a signing secret per application. HTTP jobs are signed with it, so
	// receivers can check a call comes from the scheduler. After a rotation
	// the previous secret also signs, until previous_until.
	`ALTER TABLE applications ADD COLUMN signing_secret TEXT NOT NULL DEFAULT '';
	ALTER TABLE applications ADD COLUMN previous_secret TEXT;
	ALTER TABLE applications ADD COLUMN previous_until INTEGER;
	UPDATE applications SET signing_secret = 'whsec_' || lower(hex(randomblob(32)));`,

	// 7: retries. A failed run waits as 'retrying' until retry_at, and is
	// tried again under the same id; the job stays busy meanwhile. The
	// partial index holds only waiting runs, so the scheduler's lookup
	// every second stays small however long the history is.
	`ALTER TABLE runs ADD COLUMN attempts INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE runs ADD COLUMN retry_at INTEGER;
	ALTER TABLE runs ADD COLUMN http_status INTEGER;
	CREATE INDEX runs_retry ON runs (retry_at) WHERE status = 'retrying';`,

	// 8: run details and usage. run_stats has one row per application, job
	// and hour, and outlives the runs (and jobs) it counts, so usage over a
	// year stays cheap to query after old runs are deleted. Its primary key
	// is the table (WITHOUT ROWID): no second copy of the data.
	`ALTER TABLE jobs ADD COLUMN fail_streak INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE runs ADD COLUMN duration_ms INTEGER;
	CREATE INDEX runs_started ON runs (started_at);
	CREATE TABLE run_stats (
		application_id INTEGER NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
		hour           INTEGER NOT NULL, -- start of the hour, Unix ms
		job_id         TEXT NOT NULL,    -- no foreign key: usage stays after a job is deleted
		runs           INTEGER NOT NULL,
		failures       INTEGER NOT NULL,
		retries        INTEGER NOT NULL,
		total_ms       INTEGER NOT NULL,
		max_ms         INTEGER NOT NULL,
		PRIMARY KEY (application_id, hour, job_id)
	) WITHOUT ROWID;`,

	// 9: audit log: who changed what. Never read by the scheduler itself.
	// application_id has no foreign key, so entries stay after an
	// application is deleted (the deletion itself is one of them).
	`CREATE TABLE audit_log (
		id             INTEGER PRIMARY KEY,
		at             INTEGER NOT NULL,
		application_id INTEGER,             -- the application the change was about
		key_id         INTEGER,             -- NULL for the admin key or keyless local dev
		actor          TEXT NOT NULL,       -- "admin", "local-dev" or "key:<prefix>"
		action         TEXT NOT NULL,       -- "POST /jobs", "DELETE /applications/{app}", ...
		target         TEXT NOT NULL,       -- the path, e.g. /jobs/9f2c...
		status         INTEGER NOT NULL     -- HTTP status of the answer
	);
	CREATE INDEX audit_app_at ON audit_log (application_id, at); -- one application, from/to
	CREATE INDEX audit_at ON audit_log (at);                     -- all applications, from/to`,

	// 10: dashboard users and their login sessions. Only a hash of the
	// password (PBKDF2) and of the session token (SHA-256) is stored.
	`CREATE TABLE users (
		id            INTEGER PRIMARY KEY,
		email         TEXT NOT NULL UNIQUE COLLATE NOCASE,
		password_hash TEXT NOT NULL,
		role          TEXT NOT NULL CHECK (role IN ('owner', 'viewer')),
		created_at    INTEGER NOT NULL,
		disabled_at   INTEGER
	);
	CREATE TABLE sessions (
		token_hash BLOB PRIMARY KEY,
		user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL
	) WITHOUT ROWID;
	CREATE INDEX sessions_user ON sessions (user_id);`,

	// 11: users' own AI provider keys, encrypted (see internal/keybox)
	`CREATE TABLE user_ai_keys (
		user_id    INTEGER PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
		provider   TEXT NOT NULL,
		model      TEXT NOT NULL,
		sealed_key BLOB NOT NULL,
		last4      TEXT NOT NULL,    -- shown to the user, to recognize the key
		updated_at INTEGER NOT NULL
	);`,

	// 12: AUTOINCREMENT, so an application never gets the id of a deleted
	// one, whose audit log it would then see. The counter starts above every
	// id the audit log knows. Entries up to a deletion are taken off their
	// id, as a newer application may have it already.
	`CREATE TABLE applications_new (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		name            TEXT NOT NULL UNIQUE,
		created_at      INTEGER NOT NULL, -- Unix ms
		signing_secret  TEXT NOT NULL DEFAULT '',
		previous_secret TEXT,
		previous_until  INTEGER
	);
	INSERT INTO applications_new (id, name, created_at, signing_secret, previous_secret, previous_until)
		SELECT id, name, created_at, signing_secret, previous_secret, previous_until FROM applications;
	DELETE FROM sqlite_sequence WHERE name = 'applications_new';
	INSERT INTO sqlite_sequence (name, seq) VALUES ('applications_new', max(
		(SELECT coalesce(max(id), 0) FROM applications),
		(SELECT coalesce(max(application_id), 0) FROM audit_log)));
	DROP TABLE applications;
	ALTER TABLE applications_new RENAME TO applications;
	UPDATE audit_log SET application_id = NULL
		FROM (SELECT application_id AS app, max(id) AS last FROM audit_log
			WHERE action = 'DELETE /applications/{app}' AND status = 204 GROUP BY application_id) AS deleted
		WHERE audit_log.application_id = deleted.app AND audit_log.id <= deleted.last;`,

	// 13: changes by the admin and dashboard users that are about no
	// application were filed under "default" (id 1), whose keys could then
	// read them. New ones are written without an application.
	`UPDATE audit_log SET application_id = NULL
		WHERE application_id = 1 AND key_id IS NULL
			AND (action IN ('POST /assistant', 'POST /logout', 'POST /applications') OR action GLOB '* /users*' OR action GLOB '* /me/*');`,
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
