// Package pgtest gives tests a real, throwaway Postgres: one server per test binary (initdb into a temp folder,
// listening only on a Unix socket there), and a fresh empty database per test.
//
// Needs initdb and pg_ctl on PATH (Homebrew: brew install postgresql@14). Or set SANDBOX_LAB_TEST_DB to an
// existing server's admin connection string to use it instead. With neither, tests that need Postgres are skipped.
package pgtest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
)

var (
	admin   string // connection string to the server's postgres database; "" = no server
	why     string // why there is no server
	counter atomic.Int64
)

// Main starts the server, runs the package's tests, and stops the server. Call it from TestMain.
func Main(m *testing.M) {
	stop := start()
	code := m.Run()
	stop()
	os.Exit(code)
}

func start() (stop func()) {
	if dsn := os.Getenv("SANDBOX_LAB_TEST_DB"); dsn != "" {
		admin = dsn
		return func() {}
	}
	initdb, err1 := exec.LookPath("initdb")
	pgctl, err2 := exec.LookPath("pg_ctl")
	if err1 != nil || err2 != nil {
		why = "initdb/pg_ctl not on PATH and SANDBOX_LAB_TEST_DB not set"
		return func() {}
	}
	// os.MkdirTemp, not t.TempDir: a Unix socket path must stay under ~100 bytes on macOS.
	dir, err := os.MkdirTemp("", "pg")
	if err != nil {
		why = err.Error()
		return func() {}
	}
	data := filepath.Join(dir, "data")
	if out, err := exec.Command(initdb, "-D", data, "-U", "postgres", "-A", "trust", "--no-sync").CombinedOutput(); err != nil {
		why = fmt.Sprintf("initdb: %v\n%s", err, out)
		os.RemoveAll(dir)
		return func() {}
	}
	// No TCP (listen_addresses=''), socket in dir, fsync off: test data never needs to survive a power cut.
	opts := fmt.Sprintf("-k %s -c listen_addresses='' -c fsync=off -c max_connections=200", dir)
	if out, err := exec.Command(pgctl, "-D", data, "-o", opts, "-l", filepath.Join(dir, "log"), "-w", "start").CombinedOutput(); err != nil {
		why = fmt.Sprintf("pg_ctl start: %v\n%s", err, out)
		os.RemoveAll(dir)
		return func() {}
	}
	admin = fmt.Sprintf("host=%s user=postgres dbname=postgres sslmode=disable", dir)
	return func() {
		exec.Command(pgctl, "-D", data, "-m", "immediate", "-w", "stop").Run()
		os.RemoveAll(dir)
	}
}

// DB makes a new empty database for this test and returns its connection string. It skips the test if there is
// no server.
func DB(t testing.TB) string {
	t.Helper()
	if admin == "" {
		t.Skip("no Postgres for tests: " + why)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := fmt.Sprintf("t%d_%d", os.Getpid(), counter.Add(1))
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(admin)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=disable", cfg.Host, cfg.Port, cfg.User, name)
}
