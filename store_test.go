package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openMemory(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// openFile opens a fresh database file, which uses WAL and a pool of
// connections like the image does.
func openFile(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "todo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func sameTask(a, b Task) bool {
	return a.ID == b.ID && a.Title == b.Title && a.Done == b.Done && a.CreatedAt.Equal(b.CreatedAt)
}

func TestStoreCRUD(t *testing.T) {
	ctx := context.Background()
	s := openMemory(t)

	created, err := s.Create(ctx, "  Write the runbook  ")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != 1 || created.Title != "Write the runbook" || created.Done {
		t.Fatalf("unexpected task %+v", created)
	}

	done, err := s.SetDone(ctx, created.ID, true)
	if err != nil || !done.Done {
		t.Fatalf("SetDone: %+v, %v", done, err)
	}
	got, err := s.Get(ctx, created.ID)
	if err != nil || !got.Done {
		t.Fatalf("Get after SetDone: %+v, %v", got, err)
	}

	open, closed, err := s.Counts(ctx)
	if err != nil || open != 0 || closed != 1 {
		t.Fatalf("Counts = %d, %d, %v; want 0, 1", open, closed, err)
	}

	if err := s.Delete(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: %v, want ErrNotFound", err)
	}
	if err := s.Delete(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete: %v, want ErrNotFound", err)
	}
	if _, err := s.SetDone(ctx, 99, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetDone missing: %v, want ErrNotFound", err)
	}
}

func TestStoreTitleValidation(t *testing.T) {
	ctx := context.Background()
	s := openMemory(t)
	for _, title := range []string{"", "   ", strings.Repeat("x", maxTitleLen+1)} {
		if _, err := s.Create(ctx, title); !errors.Is(err, ErrInvalidTitle) {
			t.Errorf("Create(%d chars) = %v, want ErrInvalidTitle", len(title), err)
		}
	}
	// The limit counts characters, not bytes.
	if _, err := s.Create(ctx, strings.Repeat("é", maxTitleLen)); err != nil {
		t.Errorf("200 multibyte characters rejected: %v", err)
	}
}

func TestStoreSeedOnlyWhenEmpty(t *testing.T) {
	ctx := context.Background()
	s := openMemory(t)
	if err := s.Seed(ctx, demoTasks); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx, demoTasks); err != nil {
		t.Fatal(err)
	}
	tasks, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(demoTasks) {
		t.Fatalf("got %d tasks after seeding twice, want %d", len(tasks), len(demoTasks))
	}
	for i, task := range tasks {
		if !sameTask(task, demoTasks[i]) {
			t.Errorf("task %d = %+v, want %+v", i, task, demoTasks[i])
		}
	}
}

func TestStoreResetIsDeterministic(t *testing.T) {
	ctx := context.Background()
	s := openMemory(t)
	if err := s.Seed(ctx, demoTasks); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "extra"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, 1); err != nil {
		t.Fatal(err)
	}

	tasks, err := s.Reset(ctx, demoTasks)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(demoTasks) || !sameTask(tasks[0], demoTasks[0]) {
		t.Fatalf("Reset returned %+v", tasks)
	}
	// IDs restart: the next task gets the ID after the seed.
	next, err := s.Create(ctx, "after reset")
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != int64(len(demoTasks)+1) {
		t.Fatalf("next ID after reset = %d, want %d", next.ID, len(demoTasks)+1)
	}

	empty, err := s.Reset(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("Reset without seed = %+v, %v", empty, err)
	}
}

func TestStoreGateMakesEverythingUnavailable(t *testing.T) {
	ctx := context.Background()
	s := openMemory(t)
	down := true
	s.SetGate(func() bool { return down })

	checks := map[string]error{
		"Ping":   s.Ping(ctx),
		"Seed":   s.Seed(ctx, demoTasks),
		"Delete": s.Delete(ctx, 1),
	}
	_, checks["List"] = s.List(ctx)
	_, checks["Get"] = s.Get(ctx, 1)
	_, checks["Create"] = s.Create(ctx, "x")
	_, checks["SetDone"] = s.SetDone(ctx, 1, true)
	_, _, checks["Counts"] = s.Counts(ctx)
	_, checks["Reset"] = s.Reset(ctx, demoTasks)
	for name, err := range checks {
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s with gate down = %v, want ErrUnavailable", name, err)
		}
	}

	down = false
	if err := s.Ping(ctx); err != nil {
		t.Fatalf("Ping with gate up: %v", err)
	}
}

func TestStoreListLimit(t *testing.T) {
	ctx := context.Background()
	s := openMemory(t)
	total := listLimit + 25
	for i := 0; i < total; i++ {
		if _, err := s.Create(ctx, "task"); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != listLimit {
		t.Fatalf("List returned %d, want %d", len(tasks), listLimit)
	}
	if first, last := tasks[0].ID, tasks[len(tasks)-1].ID; first != 26 || last != int64(total) {
		t.Fatalf("List spans IDs %d..%d, want 26..%d (newest, oldest first)", first, last, total)
	}
}

// With one pooled connection, a query issued while another still holds the
// connection must wait, not deadlock.
func TestStoreMemoryConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s := openMemory(t)
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := s.Create(ctx, "concurrent"); err != nil {
					errs <- err
					return
				}
				if _, err := s.List(ctx); err != nil {
					errs <- err
					return
				}
				if err := s.Ping(ctx); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	open, _, err := s.Counts(ctx)
	if err != nil || open != 100 {
		t.Fatalf("Counts open = %d, %v; want 100", open, err)
	}
}

// Two stores on one file stand in for two pods sharing a PVC.
func TestStoreSharedFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "todo.db")
	stores := make([]*Store, 2)
	for i := range stores {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		stores[i] = s
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(stores))
	for _, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Seed(ctx, demoTasks)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	created, err := stores[0].Create(ctx, "written by pod A")
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := stores[1].List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(demoTasks)+1 || tasks[len(tasks)-1].ID != created.ID {
		t.Fatalf("pod B sees %d tasks, want %d including pod A's write", len(tasks), len(demoTasks)+1)
	}
}

// The page shows the task list and a summary of counts. Read with two separate
// queries, a write landing between them made the two disagree.
func TestListAndCountsShareASnapshot(t *testing.T) {
	s := openFile(t)
	ctx := context.Background()
	stop := make(chan struct{})
	writer := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				writer <- nil
				return
			default:
			}
			task, err := s.Create(ctx, "churn")
			if err == nil {
				err = s.Delete(ctx, task.ID)
			}
			if err != nil {
				writer <- err
				return
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-writer; err != nil {
			t.Errorf("writer: %v", err)
		}
	}()

	for range 1000 {
		tasks, open, done, err := s.ListAndCounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != open+done {
			t.Fatalf("the list has %d tasks but the counts say %d open and %d done", len(tasks), open, done)
		}
	}
}

// The image runs as UID 65532, so a bind-mounted host directory is often not
// writable. SQLite's own message ("unable to open database file") does not
// say why; the error should name the directory and the UID.
func TestOpenStoreExplainsUnwritableLocation(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	readonly := filepath.Join(dir, "readonly")
	if err := os.Mkdir(readonly, 0o755); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenStore(filepath.Join(readonly, "todo.db")); err != nil {
		t.Fatal(err)
	} else {
		s.Close()
	}
	for _, name := range []string{"todo.db", "todo.db-wal", "todo.db-shm"} {
		os.Chmod(filepath.Join(readonly, name), 0o444)
	}
	t.Cleanup(func() { os.Chmod(readonly, 0o755) })
	os.Chmod(readonly, 0o555)

	uid := fmt.Sprintf("uid %d", os.Getuid())
	for _, path := range []string{
		filepath.Join(dir, "missing", "todo.db"),
		filepath.Join(locked, "todo.db"),
		filepath.Join(readonly, "todo.db"),
	} {
		s, err := OpenStore(path)
		if err == nil {
			s.Close()
			t.Errorf("OpenStore(%s) succeeded, want an error", path)
			continue
		}
		if msg := err.Error(); !strings.Contains(msg, filepath.Dir(path)) || !strings.Contains(msg, uid) {
			t.Errorf("OpenStore(%s) error %q does not name the directory and %s", path, msg, uid)
		}
	}
}

func TestFileStoreSettings(t *testing.T) {
	s := openFile(t)
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}
	var timeout int
	if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("busy_timeout = %d, %v; want 5000", timeout, err)
	}
}

// Two pods starting together on a fresh file race to switch it to WAL. That
// switch does not wait on busy_timeout, so the loser used to fail at startup.
func TestConcurrentOpenOnFreshFile(t *testing.T) {
	for run := range 100 {
		path := filepath.Join(t.TempDir(), "todo.db")
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := OpenStore(path)
				if err == nil {
					err = s.Seed(context.Background(), demoTasks)
					s.Close()
				}
				errs[i] = err
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("run %d: %v", run, err)
			}
		}
	}
}

// Restarting into the seed must give the same next ID as POST /reset.
func TestSeedAfterRestartMatchesReset(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "todo.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx, demoTasks); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "extra"); err != nil {
		t.Fatal(err)
	}
	tasks, _ := s.List(ctx)
	for _, task := range tasks {
		if err := s.Delete(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Seed(ctx, demoTasks); err != nil {
		t.Fatal(err)
	}
	afterRestart, err := s.Create(ctx, "next")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reset(ctx, demoTasks); err != nil {
		t.Fatal(err)
	}
	afterReset, err := s.Create(ctx, "next")
	if err != nil {
		t.Fatal(err)
	}
	if afterRestart.ID != afterReset.ID {
		t.Fatalf("next ID after restart = %d, after reset = %d", afterRestart.ID, afterReset.ID)
	}
}
