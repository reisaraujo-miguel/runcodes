// Package store is the judge's PostgreSQL access layer. It owns the durable
// queue: workers claim `queued` commits with SELECT ... FOR UPDATE SKIP LOCKED,
// writing only the claim (status -> compiling). Everything else the judge needs
// (test cases, files, S3 keys) is read here too.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/lib/pq"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/runcodes-icmc/judge/internal/config"
	"github.com/runcodes-icmc/judge/internal/model"
)

// Store wraps the database handle.
type Store struct {
	db *sql.DB
}

// New opens the connection pool. Connections are established lazily, so a
// database that is not up yet does not prevent the process from starting;
// readiness (and each claim) reports the failure instead.
func New(cfg *config.Config) (*Store, error) {
	driverName := "postgres"
	instrumented, err := otelsql.Register("postgres",
		otelsql.WithAttributes(semconv.DBSystemNamePostgreSQL),
	)
	if err != nil {
		slog.Warn("could not instrument the database driver; using lib/pq directly",
			slog.String("error", err.Error()),
		)
	} else {
		driverName = instrumented
	}

	db, err := sql.Open(driverName, cfg.DB.DSN())
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(cfg.DB.MaxOpenConns)
	db.SetMaxIdleConns(cfg.DB.MaxIdleConns)

	if _, err := otelsql.RegisterDBStatsMetrics(db,
		otelsql.WithAttributes(semconv.DBSystemNamePostgreSQL),
	); err != nil {
		slog.Debug("could not register database pool metrics",
			slog.String("error", err.Error()),
		)
	}

	return NewWithDB(db), nil
}

// NewWithDB wraps an existing database handle. Used by tests.
func NewWithDB(db *sql.DB) *Store { return &Store{db: db} }

// Close releases the pool.
func (s *Store) Close() error { return s.db.Close() }

// Ping reports whether Postgres is reachable (used by the Ready RPC and
// the /readyz HTTP probe).
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// QueueStats reports how many commits are waiting and how long the oldest one
// has been waiting. It is used by the async OTel queue metrics callback; the
// query is intentionally independent of the claim transaction so it never
// blocks a worker.
func (s *Store) QueueStats(ctx context.Context) (model.QueueStats, error) {
	var stats model.QueueStats

	err := s.db.QueryRowContext(ctx, `
		SELECT count(*),
		       COALESCE(EXTRACT(EPOCH FROM (now() - min(created_at))), 0)::float8
		FROM commits
		WHERE status = 'queued'`).Scan(&stats.Depth, &stats.OldestSeconds)
	if err != nil {
		return model.QueueStats{}, fmt.Errorf("query queue stats: %w", err)
	}

	return stats, nil
}

// Claim atomically takes the oldest `queued` commit, marking it `compiling`.
// It returns (nil, nil) when the queue is empty.
func (s *Store) Claim(ctx context.Context) (*model.Commit, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		commit model.Commit
		userID sql.NullInt64
		s3Key  sql.NullString
	)

	err = tx.QueryRowContext(ctx, `
		SELECT id, user_id, exercise_id, s3_key
		FROM commits
		WHERE status = 'queued'
		ORDER BY created_at ASC
		FOR UPDATE SKIP LOCKED
		LIMIT 1`).Scan(&commit.ID, &userID, &commit.ExerciseID, &s3Key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("select queued commit: %w", err)
	}

	if !s3Key.Valid || s3Key.String == "" {
		// A queued row with no source object can never be processed. Mark it
		// terminal and commit; rolling back would leave it `queued`, and since
		// every poll orders by created_at that same row would be selected again
		// forever, starving every later submission.
		return s.markTerminal(ctx, tx, commit.ID, "queued commit without an s3_key")
	}

	commit.S3Key = s3Key.String
	if userID.Valid {
		commit.UserID = userID.Int64
	}

	// Mark the commit as `compiling` so other workers skip it, and read back how
	// long it waited in the same statement. Both ends of the queue-wait phase
	// come from the database's clock (now() and created_at), so the measurement
	// cannot absorb a disagreement between the judge host and the database host.
	var waitSeconds sql.NullFloat64
	if err := tx.QueryRowContext(ctx, `
		UPDATE commits SET status = 'compiling', compilation_started = now()
		WHERE id = $1
		RETURNING EXTRACT(EPOCH FROM (now() - created_at))::float8`, commit.ID,
	).Scan(&waitSeconds); err != nil {
		return nil, fmt.Errorf("claim commit %d: %w", commit.ID, err)
	}
	if waitSeconds.Valid {
		wait := time.Duration(waitSeconds.Float64 * float64(time.Second))
		if wait < 0 {
			wait = 0
		}
		commit.QueueWait = wait
		commit.HasQueueWait = true
	}

	// `ghost` exercises re-use the real exercise's test cases/files.
	err = tx.QueryRowContext(ctx, `
		SELECT CASE WHEN ghost AND real_id IS NOT NULL THEN real_id ELSE id END
		FROM exercises WHERE id = $1`, commit.ExerciseID).Scan(&commit.RealExerciseID)
	if errors.Is(err, sql.ErrNoRows) {
		// The exercise is gone (or the commit has none), so this commit can never
		// be graded. It must leave the queue in this transaction: returning an
		// error would roll back and leave it queued, and the next poll would select
		// the same oldest row again, starving every later submission.
		return s.markTerminal(ctx, tx, commit.ID, fmt.Sprintf("exercise %d not found", commit.ExerciseID))
	}
	if err != nil {
		return nil, fmt.Errorf("resolve real exercise: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim: %w", err)
	}
	return &commit, nil
}

// markTerminal settles a claimed commit that can never be processed, inside the
// claim transaction, and reports an empty queue so the caller's drain loop moves
// on to the next row. Rolling back instead would leave the row `queued`, and
// because every poll takes the oldest row first it would be selected again on
// every poll — starving every submission behind it.
func (s *Store) markTerminal(
	ctx context.Context, tx *sql.Tx, commitID int64, reason string,
) (*model.Commit, error) {
	slog.WarnContext(ctx, "marking a queued commit as server_error",
		slog.Int64("commit_id", commitID),
		slog.String("reason", reason),
	)

	if _, err := tx.ExecContext(ctx,
		`UPDATE commits SET status = 'server_error' WHERE id = $1`, commitID,
	); err != nil {
		return nil, fmt.Errorf("mark commit %d as server_error: %w", commitID, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit terminal claim %d: %w", commitID, err)
	}

	return nil, nil
}

// FetchTestCases returns the test cases of an exercise (ordered by id), each
// with the paths of its attached files.
func (s *Store) FetchTestCases(ctx context.Context, commitID, exerciseID int64) ([]model.TestCase, error) {
	// Fetch the test cases first, then fetch the files in a second query to avoid
	// the N+1 problem. We use a map to associate test case IDs with their files.
	// The limits come from the snapshot the backend wrote when it queued this
	// commit, not from the test case row: they are resolved for the submission's
	// language and frozen, so an exercise edited while the run was queued cannot
	// change what this submission is graded against.
	rows, err := s.db.QueryContext(ctx, `
		SELECT tc.id, tc.exercise_id, cl.case_number, tc.input_type::text,
		       COALESCE(tc.input, ''),
		       tc.expected_output_type::text, COALESCE(tc.expected_output, ''),
		       tc.show_input, tc.show_expected_output, tc.show_user_output,
		       cl.cpu_time_limit_seconds, cl.mem_usage_limit_bytes,
		       cl.stack_limit_bytes, cl.file_size_limit_bytes
		FROM exercises_test_cases tc
		JOIN commit_test_case_limits cl
		  ON cl.exercise_test_case_id = tc.id AND cl.commit_id = $2
		WHERE tc.exercise_id = $1
		ORDER BY tc.id`, exerciseID, commitID)
	if err != nil {
		return nil, fmt.Errorf("query test cases: %w", err)
	}
	defer rows.Close()

	// Scan the test cases into a slice and collect their IDs for the next query.
	var cases []model.TestCase
	var ids []int64

	for rows.Next() {
		// Scan each test case row into a TestCase struct.
		var tc model.TestCase

		if err := rows.Scan(
			&tc.ID, &tc.ExerciseID, &tc.Number, &tc.InputType, &tc.Input,
			&tc.ExpectedOutputType, &tc.ExpectedOutput,
			&tc.ShowInput, &tc.ShowExpectedOutput, &tc.ShowUserOutput,
			&tc.CPUTimeLimit, &tc.MemUsageLimit, &tc.StackLimit, &tc.FileSizeLimit,
		); err != nil {
			return nil, fmt.Errorf("scan test case: %w", err)
		}

		cases = append(cases, tc)
		ids = append(ids, tc.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate test cases: %w", err)
	}

	// Test-case ids are platform-wide; the student sees each exercise's cases
	// from 1. The number is read from the commit's snapshot, where the backend
	// froze it when the commit was queued: everything user-facing (the results
	// strip and the generated-file paths) uses it, while events keep the id for
	// persistence. A snapshot row without a number (a commit queued before the
	// numbering was frozen) falls back to its position in the query.
	for i := range cases {
		if cases[i].Number <= 0 {
			cases[i].Number = i + 1
		}
	}

	if len(cases) == 0 {
		// The join above drops a case whose snapshot row is missing, and grading
		// zero cases would report an ungraded run as if the exercise had none. A
		// commit queued before the snapshot existed (or by a node that predates
		// it) lands here, so say so instead of finalizing in silence.
		var unsnapshotted int
		if err := s.db.QueryRowContext(ctx, `
			SELECT count(*)
			FROM exercises_test_cases tc
			WHERE tc.exercise_id = $1
			  AND NOT EXISTS (
			      SELECT 1 FROM commit_test_case_limits cl
			      WHERE cl.commit_id = $2 AND cl.exercise_test_case_id = tc.id
			  )`, exerciseID, commitID).Scan(&unsnapshotted); err != nil {
			return nil, fmt.Errorf("check the limit snapshot: %w", err)
		}
		if unsnapshotted > 0 {
			return nil, fmt.Errorf(
				"commit %d has no limits snapshot for exercise %d (%d case(s) missing)",
				commitID, exerciseID, unsnapshotted,
			)
		}
		return cases, nil
	}

	// Fetch the files for the test cases in a single query using the collected IDs.
	frows, err := s.db.QueryContext(ctx, `
		SELECT exercise_test_case_id, path
		FROM exercises_test_cases_files
		WHERE exercise_test_case_id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("query test case files: %w", err)
	}
	defer frows.Close()

	// Map test case IDs to their associated file paths.
	byID := make(map[int64][]string)

	for frows.Next() {
		var id int64
		var path string

		if err := frows.Scan(&id, &path); err != nil {
			return nil, fmt.Errorf("scan test case file: %w", err)
		}

		byID[id] = append(byID[id], path)
	}
	if err := frows.Err(); err != nil {
		return nil, fmt.Errorf("iterate test case files: %w", err)
	}

	// Associate the fetched files with their corresponding test cases.
	for i := range cases {
		cases[i].Files = byID[cases[i].ID]
	}

	return cases, nil
}

// FetchCompilationFiles returns the exercise's extra source files (S3 paths).
func (s *Store) FetchCompilationFiles(ctx context.Context, exerciseID int64) ([]string, error) {
	// Fetch the compilation files for the exercise, ordered by their ID.
	rows, err := s.db.QueryContext(ctx, `
		SELECT path FROM exercises_compilation_files
		WHERE exercise_id = $1
		ORDER BY id`, exerciseID)
	if err != nil {
		return nil, fmt.Errorf("query compilation files: %w", err)
	}
	defer rows.Close()

	// Scan the paths into a slice of strings.
	var paths []string

	for rows.Next() {
		var p string

		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan compilation file: %w", err)
		}

		paths = append(paths, p)
	}

	return paths, rows.Err()
}
