package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	// ErrUnavailable covers every database failure, real or injected with
	// the db_down fault. Handlers turn it into 503 and /readyz fails on it.
	ErrUnavailable = errors.New("database unavailable")
	// ErrNotFound means no task has the requested ID.
	ErrNotFound = errors.New("task not found")
	// ErrInvalidTitle rejects empty or overlong titles.
	ErrInvalidTitle = fmt.Errorf("title must be 1 to %d characters", maxTitleLen)
)

const (
	maxTitleLen = 200
	// listLimit caps how many tasks the page and the API return, so a load
	// test that creates thousands of tasks cannot make every page huge.
	listLimit = 200
)

// Task is one to-do item.
type Task struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	Done      bool      `json:"done"`
	CreatedAt time.Time `json:"created_at"`
}

// demoTasks is what SEED=demo loads. IDs and timestamps are fixed so that a
// fresh seed and POST /reset always produce byte-identical API output.
var demoTasks = []Task{
	{ID: 1, Title: "Patch the web servers", Done: true, CreatedAt: time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)},
	{ID: 2, Title: "Check last night's backups", Done: true, CreatedAt: time.Date(2026, 1, 5, 9, 15, 0, 0, time.UTC)},
	{ID: 3, Title: "Rotate the TLS certificate", Done: false, CreatedAt: time.Date(2026, 1, 5, 9, 30, 0, 0, time.UTC)},
	{ID: 4, Title: "Add a readiness probe", Done: false, CreatedAt: time.Date(2026, 1, 5, 9, 45, 0, 0, time.UTC)},
	{ID: 5, Title: "Write the incident postmortem", Done: false, CreatedAt: time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)},
}

const schema = `
CREATE TABLE IF NOT EXISTS tasks (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	title      TEXT    NOT NULL,
	done       INTEGER NOT NULL DEFAULT 0,
	created_at TEXT    NOT NULL
)`

// Store keeps tasks in SQLite.
type Store struct {
	db *sql.DB
	// down reports whether the db_down fault is on. It is nil until
	// SetGate is called, so startup seeding always reaches the database.
	down func() bool
}

// OpenStore opens (or creates) the database at path and applies the schema.
// The path ":memory:" gives a throwaway database that lives in this process.
func OpenStore(path string) (*Store, error) {
	memory := path == ":memory:"
	dsn := path
	if !memory {
		// WAL lets readers run while a writer commits, busy_timeout makes a
		// writer wait for the lock instead of failing at once (two pods can
		// share one file on a single-node PVC; see the retry below for the
		// first open), and txlock=immediate takes the write lock at BEGIN so
		// concurrent transactions cannot deadlock.
		// temp_store=memory keeps SQLite's scratch files off the root
		// filesystem, which the Kubernetes example mounts read-only.
		dsn = "file:" + path + "?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate&_pragma=temp_store(memory)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if memory {
		// Every connection to ":memory:" is its own empty database, so the
		// pool must hold exactly one connection and never close it.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(0)
		db.SetConnMaxIdleTime(0)
	} else {
		db.SetMaxOpenConns(8)
		db.SetMaxIdleConns(8)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The first connection to a fresh file switches it to WAL. That switch
	// needs an exclusive lock and does not wait on busy_timeout, so a second
	// pod opening the same new file at that moment gets SQLITE_BUSY. Retry
	// until the switch is done; after that, opens never contend this way.
	for {
		_, err = db.ExecContext(ctx, schema)
		if !isBusy(err) || ctx.Err() != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		db.Close()
		if !memory && isUnwritable(err) {
			// SQLite does not say why. In the image the usual cause is a
			// bind-mounted host directory that UID 65532 cannot write.
			err = fmt.Errorf("%w: the directory %s must exist, and uid %d must be able to write to it and to the database files in it",
				err, filepath.Dir(path), os.Getuid())
		}
		return nil, err
	}
	return &Store{db: db}, nil
}

// sqliteCode returns the primary result code of a SQLite error, or 0.
func sqliteCode(err error) int {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return 0
	}
	return e.Code() & 0xff
}

func isBusy(err error) bool { return sqliteCode(err) == sqlite3.SQLITE_BUSY }

// isUnwritable reports whether SQLite could not open or could not write the
// database file.
func isUnwritable(err error) bool {
	switch sqliteCode(err) {
	case sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY:
		return true
	}
	return false
}

// SetGate installs the check that simulates an unreachable database.
func (s *Store) SetGate(down func() bool) { s.down = down }

// DB exposes the pool for the connection-stats metrics.
func (s *Store) DB() *sql.DB { return s.db }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// query is the one way to the database after startup. It runs fn unless the
// db_down fault is on, and turns whatever went wrong into ErrNotFound,
// ErrUnavailable with the cause in its text, or context.Canceled when the
// caller gave up. A deadline is not the caller giving up: the server set it,
// so running out of time means the database was too slow.
//
// Every method that runs a query must do so inside fn.
func (s *Store) query(ctx context.Context, fn func() error) error {
	err := ErrUnavailable
	if s.down == nil || !s.down() {
		err = fn()
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(ctx.Err(), context.Canceled):
		// Ask ctx, not err: a transaction cut short by a cancelled context
		// can fail with sql.ErrTxDone, which does not mention it.
		return context.Canceled
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err == ErrUnavailable:
		return err
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// Ping runs a real query against the tasks table, for /readyz.
func (s *Store) Ping(ctx context.Context) error {
	return s.query(ctx, func() error {
		var exists bool
		return s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks)`).Scan(&exists)
	})
}

// querier is what the read queries need, from either *sql.DB or *sql.Tx.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// List returns the newest listLimit tasks, oldest first.
func (s *Store) List(ctx context.Context) (tasks []Task, err error) {
	err = s.query(ctx, func() (err error) {
		tasks, err = listTasks(ctx, s.db)
		return err
	})
	return tasks, err
}

func listTasks(ctx context.Context, q querier) ([]Task, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, title, done, created_at FROM (
			SELECT id, title, done, created_at FROM tasks ORDER BY id DESC LIMIT ?
		) ORDER BY id`, listLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tasks, nil
}

// Get returns one task.
func (s *Store) Get(ctx context.Context, id int64) (Task, error) {
	return s.queryTask(ctx, `SELECT id, title, done, created_at FROM tasks WHERE id = ?`, id)
}

// Create adds a task with the given title.
func (s *Store) Create(ctx context.Context, title string) (Task, error) {
	title = strings.TrimSpace(title)
	if n := utf8.RuneCountInString(title); n == 0 || n > maxTitleLen {
		return Task{}, ErrInvalidTitle
	}
	now := time.Now().UTC().Format(time.RFC3339)
	return s.queryTask(ctx,
		`INSERT INTO tasks (title, done, created_at) VALUES (?, 0, ?) RETURNING id, title, done, created_at`,
		title, now)
}

// SetDone marks a task done or not done.
func (s *Store) SetDone(ctx context.Context, id int64, done bool) (Task, error) {
	return s.queryTask(ctx,
		`UPDATE tasks SET done = ? WHERE id = ? RETURNING id, title, done, created_at`, done, id)
}

// queryTask runs a statement that returns one task.
func (s *Store) queryTask(ctx context.Context, stmt string, args ...any) (t Task, err error) {
	err = s.query(ctx, func() (err error) {
		t, err = scanTask(s.db.QueryRowContext(ctx, stmt, args...))
		return err
	})
	return t, err
}

// Delete removes a task.
func (s *Store) Delete(ctx context.Context, id int64) error {
	return s.query(ctx, func() error {
		res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			err = sql.ErrNoRows // query turns this into ErrNotFound
		}
		return err
	})
}

// ListAndCounts returns List and Counts from one snapshot of the database, so
// the page's summary always matches the tasks it shows.
func (s *Store) ListAndCounts(ctx context.Context) (tasks []Task, open, done int, err error) {
	err = s.query(ctx, func() error {
		// ReadOnly makes the driver send a plain BEGIN instead of the BEGIN
		// IMMEDIATE that _txlock asks for, so the page never waits for the
		// write lock. In WAL mode the first read fixes the snapshot both
		// queries see.
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if tasks, err = listTasks(ctx, tx); err != nil {
			return err
		}
		open, done, err = countTasks(ctx, tx)
		return err
	})
	if err != nil {
		return nil, 0, 0, err
	}
	return tasks, open, done, nil
}

// Counts returns how many tasks are open and done.
func (s *Store) Counts(ctx context.Context) (open, done int, err error) {
	err = s.query(ctx, func() (err error) {
		open, done, err = countTasks(ctx, s.db)
		return err
	})
	return open, done, err
}

func countTasks(ctx context.Context, q querier) (open, done int, err error) {
	err = q.QueryRowContext(ctx,
		`SELECT coalesce(sum(done = 0), 0), coalesce(sum(done = 1), 0) FROM tasks`).Scan(&open, &done)
	return open, done, err
}

// Seed loads the named sample set if the table is empty. It runs in one
// write transaction, so two pods starting at once cannot both seed.
func (s *Store) Seed(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	return s.query(ctx, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks)`).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
		// Restart IDs as Reset does, so restarting into the seed and POST
		// /reset give the same next ID even after every task was deleted.
		if err := restartIDs(ctx, tx); err != nil {
			return err
		}
		if err := insertDemo(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// Reset deletes every task, restarts IDs at 1, and re-seeds when seed is set.
// It returns the resulting task list.
func (s *Store) Reset(ctx context.Context, seed string) (tasks []Task, err error) {
	err = s.query(ctx, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `DELETE FROM tasks`); err != nil {
			return err
		}
		if err := restartIDs(ctx, tx); err != nil {
			return err
		}
		if seed != "" {
			if err := insertDemo(ctx, tx); err != nil {
				return err
			}
		}
		// List inside the transaction, so nothing after the commit can fail:
		// once the wipe is committed, the handler has the result and logs
		// the reset.
		if tasks, err = listTasks(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// restartIDs drops the AUTOINCREMENT high-water mark, so new IDs continue
// from the tasks in the table, not from tasks deleted earlier.
func restartIDs(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name = 'tasks'`)
	return err
}

func insertDemo(ctx context.Context, tx *sql.Tx) error {
	for _, t := range demoTasks {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tasks (id, title, done, created_at) VALUES (?, ?, ?, ?)`,
			t.ID, t.Title, t.Done, t.CreatedAt.Format(time.RFC3339))
		if err != nil {
			return err
		}
	}
	return nil
}

type scanner interface{ Scan(dest ...any) error }

func scanTask(sc scanner) (Task, error) {
	var t Task
	var created string
	if err := sc.Scan(&t.ID, &t.Title, &t.Done, &created); err != nil {
		return Task{}, err
	}
	ts, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return Task{}, err
	}
	t.CreatedAt = ts
	return t, nil
}
