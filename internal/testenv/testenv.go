// Package testenv fences a test binary off the developer's home directory.
//
// vx-muro's tests shell out to git and to the go tool, and exercise code that
// resolves paths through $HOME and the XDG base directories. A suite that does
// not fence those runs against whatever the developer happens to have: their
// ~/.gitconfig (commit.gpgsign=true makes every test commit prompt for a key,
// a configured identity leaks into asserted output) and an exported
// XDG_CONFIG_HOME silently decide what the suite asserts, and the suite writes
// into a tree that is not its own.
//
// The fence is per-package because Go gives no module-wide test hook, and it
// hangs off TestMain rather than each TestXxx so that a plain `func
// TestSomething` added later is covered without anyone remembering to opt in.
// Ported from kref's internal/testenv.
//
// It also holds the one bound on how long specs wait (Patience), and how
// specs damage a database in use (DamageTable).
package testenv

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
)

// Patience is how long a spec waits for something that must happen but whose
// speed is not its subject: a write's deadline, a condition polled for, a
// channel. It costs nothing when the spec passes, so it allows for a machine
// too busy to run the suite at its usual speed. A spec about a deadline sets
// a short one of its own. It is Gomega's default for Eventually too.
const Patience = 2 * time.Minute

// DamageTable makes SQLite report the database file db malformed, on every
// connection but the one used here, from its next statement on: it spoils
// the definition of table. repair undoes that. It uses the SQLite driver the
// test binary was built with.
func DamageTable(t testing.TB, db, table string) (repair func()) {
	t.Helper()
	conn, err := sql.Open(sql.Drivers()[0], "file:"+db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	conn.SetMaxOpenConns(1) // the pragmas are the connection's
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(stmt, args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var definition string
	var version int
	if err := conn.QueryRow(`SELECT sql FROM sqlite_master WHERE name = ?`, table).Scan(&definition); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`PRAGMA schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	exec(`PRAGMA busy_timeout = 60000`)
	exec(`PRAGMA writable_schema = ON`)
	// The other connections read the schema again when its version changes.
	define := func(sql string) {
		t.Helper()
		version++
		exec(`UPDATE sqlite_master SET sql = ? WHERE name = ?`, sql, table)
		exec(fmt.Sprintf(`PRAGMA schema_version = %d`, version))
	}
	define(`CREATE TABLE damaged`)
	return func() { t.Helper(); define(definition) }
}

// RealHome is the home directory the test binary started in, captured before
// Main redirects HOME.
//
// Canary specs need it. os.UserHomeDir resolves through $HOME, so once the
// fence is up it reports the throwaway directory; a canary that compares
// against it is comparing the fence to itself, and cannot tell a fence from a
// leak.
var RealHome string

// Main runs a package's tests with HOME and every XDG base directory pointed at
// a throwaway tree, then exits with the suite's status. Use it as the whole body
// of a package's TestMain:
//
//	func TestMain(m *testing.M) { testenv.Main(m) }
//
// Specs that need their own home still set one; this runs first and is
// overridden by any Setenv on top of it.
func Main(m *testing.M) {
	os.Exit(run(m))
}

// run is separate from Main so its deferred cleanup happens before os.Exit,
// which runs no deferred functions at all.
func run(m *testing.M) int {
	restore, err := isolate()
	if err != nil {
		fmt.Fprintf(os.Stderr, "testenv: %v\n", err)
		return 1
	}
	defer restore()
	gomega.SetDefaultEventuallyTimeout(Patience)
	return m.Run()
}

// gitRepoVars tie git to a repository whatever directory it runs in
// (`git rev-parse --local-env-vars`). Git exports some of them to its hooks, so
// a suite run from one would have git write to the developer's repository.
var gitRepoVars = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_CONFIG", "GIT_CONFIG_COUNT",
	"GIT_CONFIG_PARAMETERS", "GIT_DIR", "GIT_GRAFT_FILE", "GIT_IMPLICIT_WORK_TREE",
	"GIT_INDEX_FILE", "GIT_NO_REPLACE_OBJECTS", "GIT_OBJECT_DIRECTORY", "GIT_PREFIX",
	"GIT_REPLACE_REF_BASE", "GIT_SHALLOW_FILE", "GIT_WORK_TREE",
}

// isolate redirects HOME, the XDG base directories, gpg and git's configuration,
// and unties git from any repository, returning a function that removes the throwaway tree.
//
// The XDG variables are set explicitly rather than left to fall back to the new
// HOME, because a developer's environment commonly exports XDG_CONFIG_HOME
// already, and an inherited one points straight back at the real config that
// moving HOME was meant to fence off.
//
// The tree is left EMPTY. Nothing a suite asserts should come from the ambient
// environment, so a spec that wants a file writes it into this directory itself.
func isolate() (restore func(), err error) {
	// Before the override: os.UserHomeDir and os.UserCacheDir resolve through
	// $HOME and $XDG_CACHE_HOME.
	RealHome, err = os.UserHomeDir()
	if err != nil {
		// A machine with no home is one where none of this can leak, but it is
		// also one where the canaries cannot say so. Refusing is the honest
		// answer, and every environment that runs these tests has a HOME.
		return nil, fmt.Errorf("resolve the real home directory: %w", err)
	}
	goEnv, err := realGoEnv(RealHome)
	if err != nil {
		return nil, err
	}
	home, err := os.MkdirTemp("", "vx-muro-testenv-")
	if err != nil {
		return nil, fmt.Errorf("create a throwaway home: %w", err)
	}
	// gpg refuses a keyring others can read.
	if err := os.Chmod(home, 0o700); err != nil {
		_ = os.RemoveAll(home)
		return nil, fmt.Errorf("tighten the throwaway home: %w", err)
	}
	env := map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"XDG_CACHE_HOME":      filepath.Join(home, ".cache"),
		"XDG_DATA_HOME":       filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"GNUPGHOME":           filepath.Join(home, ".gnupg"),
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_SYSTEM":   os.DevNull,
		"GIT_AUTHOR_NAME":     "vx-muro-test",
		"GIT_AUTHOR_EMAIL":    "vx-muro-test@invalid",
		"GIT_COMMITTER_NAME":  "vx-muro-test",
		"GIT_COMMITTER_EMAIL": "vx-muro-test@invalid",
	}
	for k, v := range goEnv {
		env[k] = v
	}
	for _, k := range gitRepoVars {
		if err := os.Unsetenv(k); err != nil {
			_ = os.RemoveAll(home)
			return nil, fmt.Errorf("unset %s: %w", k, err)
		}
	}
	for k, v := range env {
		if err := os.Setenv(k, v); err != nil {
			_ = os.RemoveAll(home)
			return nil, fmt.Errorf("set %s: %w", k, err)
		}
	}
	return func() { _ = os.RemoveAll(home) }, nil
}

// realGoEnv pins the go tool's caches to the real ones. Left alone they would
// derive from the throwaway HOME, so a test that runs `go build` would start
// with a cold build cache and re-download every module. The values follow
// `go env` semantics: the environment wins, otherwise the default derived from
// the real home (GOPATH=$HOME/go, GOMODCACHE=$GOPATH/pkg/mod,
// GOCACHE=<user cache dir>/go-build).
func realGoEnv(realHome string) (map[string]string, error) {
	gopath := os.Getenv("GOPATH")
	if gopath == "" {
		gopath = filepath.Join(realHome, "go")
	}
	modcache := os.Getenv("GOMODCACHE")
	if modcache == "" {
		modcache = filepath.Join(strings.Split(gopath, string(os.PathListSeparator))[0], "pkg", "mod")
	}
	gocache := os.Getenv("GOCACHE")
	if gocache == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("resolve the real user cache directory: %w", err)
		}
		gocache = filepath.Join(cache, "go-build")
	}
	return map[string]string{"GOPATH": gopath, "GOMODCACHE": modcache, "GOCACHE": gocache}, nil
}
