package engine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// GH#1448 — cli and the app opened DIFFERENT databases. `DefaultDBPath` looked
// for `…/Application Support/skrptiq/data/skrptiq.db`, the app writes
// `userData/data/engine.db`, and the miss fell through SILENTLY to
// `~/.skrptiq/skrptiq.db`.
//
// THE SILENCE IS WHAT THESE TESTS ARE ABOUT. A wrong path that FAILED would have
// been caught the first time anyone ran a command. The old one produced a
// plausible answer from the wrong database, and it was self-ratifying because
// the fallback file exists precisely because cli created it.
//
// So every case below asserts a PAIR: the right database is opened, AND the
// wrong-database case is announced. A fix covering only the happy path leaves
// the masking intact for the next path change, which is how this survived.

// ── PER-PLATFORM RESOLUTION ─────────────────────────────────────────────────
//
// All three, not just the one the suite runs on. The old code hardcoded
// `Library/Application Support` and nothing could notice, because there was no
// way to ask it about Linux or Windows.

func TestGH1448_AppUserDataDir_AllThreePlatforms(t *testing.T) {
	const home = "/home/testuser"
	for _, c := range []struct{ goos, want string }{
		{"darwin", "/home/testuser/Library/Application Support/skrptiq"},
		{"linux", "/home/testuser/.config/skrptiq"},
		{"windows", "/home/testuser/AppData/Roaming/skrptiq"},
		// An unknown platform must land on the XDG default rather than empty:
		// returning "" would make the app's database unresolvable and push every
		// user onto the silent fallback the whole issue is about.
		{"freebsd", "/home/testuser/.config/skrptiq"},
	} {
		got := appUserDataDirFor(c.goos, home)
		if filepath.ToSlash(got) != c.want {
			t.Errorf("%s: appUserDataDirFor = %q, want %q", c.goos, got, c.want)
		}
	}

	// No home, no guess.
	if got := appUserDataDirFor("darwin", ""); got != "" {
		t.Errorf("with no home directory, got %q, want empty", got)
	}
}

// The filename is the other half of the defect, and it is `engine.db` on every
// platform — the app opens `userData/data/engine.db` (engine.ts:592).
func TestGH1448_TheAppDatabaseIsEngineDB_NotSkrptiqDB(t *testing.T) {
	path := appDBPath()
	if path == "" {
		t.Skip("no home directory on this machine")
	}
	if filepath.Base(path) != "engine.db" {
		t.Errorf("appDBPath = %q; the app writes engine.db, and skrptiq.db at that "+
			"location is the PRE-MIGRATION sql.js database", path)
	}
	if !strings.HasSuffix(filepath.ToSlash(filepath.Dir(path)), "/data") {
		t.Errorf("appDBPath = %q; expected it inside the app's data/ directory", path)
	}
	// And the legacy path is the one that must never be opened.
	if filepath.Base(legacyAppDBPath()) != "skrptiq.db" {
		t.Errorf("legacyAppDBPath = %q, want it to name skrptiq.db", legacyAppDBPath())
	}
}

// ── THE PAIR: THE APP'S DATABASE IS PREFERRED, AND ITS ABSENCE IS LOUD ──────
//
// resolveIn drives the real decision logic against a synthetic home so both
// halves can be exercised. The production functions read os.UserHomeDir, so
// these use HOME via t.Setenv — which os.UserHomeDir honours on unix.

func withHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("HOME override does not steer os.UserHomeDir on Windows")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Assert the override actually took: a test that silently kept the real home
	// would read the developer's own databases and pass for the wrong reason.
	got, err := os.UserHomeDir()
	if err != nil || got != home {
		t.Fatalf("HOME override did not take (got %q, err %v) — this test would "+
			"otherwise run against the real home directory", got, err)
	}
	return home
}

func TestGH1448_TheAppsDatabaseIsUsedWhenPresent(t *testing.T) {
	home := withHome(t)

	appPath := appDBPath()
	if err := os.MkdirAll(filepath.Dir(appPath), 0o755); err != nil {
		t.Fatalf("make app data dir: %v", err)
	}
	if err := os.WriteFile(appPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("plant the app database: %v", err)
	}

	choice, err := ResolveDB()
	if err != nil {
		t.Fatalf("ResolveDB errored with the app's database present: %v", err)
	}
	if choice.Path != appPath {
		t.Errorf("opened %q, want the app's database %q", choice.Path, appPath)
	}
	if choice.Source != DBSourceAppShared {
		t.Errorf("source = %q, want %q", choice.Source, DBSourceAppShared)
	}
	// THE CLEAN SHARED CASE IS THE ONLY SILENT ONE.
	if len(choice.Notices) != 0 {
		t.Errorf("notices = %v; the shared-database case with no stranded cli data "+
			"must say nothing", choice.Notices)
	}
	_ = home
}

// THE HALF THAT WAS MISSING. Absence must be ANNOUNCED, not absorbed.
func TestGH1448_AbsenceOfTheAppsDatabaseIsAnnounced(t *testing.T) {
	home := withHome(t)

	// Premise: the app's database really is absent.
	if _, err := os.Stat(appDBPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the app's database unexpectedly exists at %q (%v) — this case is "+
			"not being exercised", appDBPath(), err)
	}

	choice, err := ResolveDB()
	if err != nil {
		t.Fatalf("ResolveDB errored: %v", err)
	}
	if choice.Source != DBSourceCLILocal {
		t.Fatalf("source = %q, want %q", choice.Source, DBSourceCLILocal)
	}
	if want := filepath.Join(home, ".skrptiq", "skrptiq.db"); choice.Path != want {
		t.Errorf("path = %q, want the cli-local database %q", choice.Path, want)
	}

	if len(choice.Notices) == 0 {
		t.Fatal("NO NOTICE. Falling back to a different database without saying so is " +
			"the defect of GH#1448, not a tidy default: the user gets a plausible " +
			"answer from the wrong store and nothing tells them")
	}
	joined := strings.Join(choice.Notices, " ")
	// The notice has to NAME both databases, or it does not let anyone diagnose.
	if !strings.Contains(joined, choice.Path) {
		t.Errorf("the notice does not name the database that WAS opened: %q", joined)
	}
	if !strings.Contains(joined, choice.AppPath) {
		t.Errorf("the notice does not name the app database that was looked for: %q", joined)
	}
	if !strings.Contains(strings.ToLower(joined), "separate") {
		t.Errorf("the notice does not say the stores are separate: %q", joined)
	}
}

// ── THE LEGACY DATABASE IS REFUSED, NOT OPENED ──────────────────────────────
//
// Finding `skrptiq.db` at the app's location is WORSE than missing it: it is an
// un-migrated sql.js file with a different schema, and the old code would have
// opened it and called it the app's live store.
func TestGH1448_ALegacyDatabaseAtTheAppsLocationIsRefused(t *testing.T) {
	withHome(t)

	legacy := legacyAppDBPath()
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatalf("make app data dir: %v", err)
	}
	if err := os.WriteFile(legacy, []byte("sqljs"), 0o644); err != nil {
		t.Fatalf("plant the legacy database: %v", err)
	}
	// Premise: the real database is NOT there, so the legacy branch is reached.
	if _, err := os.Stat(appDBPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("engine.db exists, so the legacy branch is not being exercised")
	}

	choice, err := ResolveDB()
	if err == nil {
		t.Fatalf("ResolveDB returned %q with a legacy sql.js database present — it "+
			"must refuse rather than open it", choice.Path)
	}
	if !errors.Is(err, ErrLegacyAppDB) {
		t.Errorf("error does not wrap ErrLegacyAppDB: %v", err)
	}
	if !strings.Contains(err.Error(), legacy) {
		t.Errorf("the refusal does not name the file: %v", err)
	}
	// It must NOT silently fall through to the cli-local database either — that
	// would reintroduce the masking from the other direction.
	if choice.Path != "" {
		t.Errorf("a refusal returned a usable path %q", choice.Path)
	}
	// And nothing was deleted or moved.
	if b, rerr := os.ReadFile(legacy); rerr != nil || string(b) != "sqljs" {
		t.Errorf("the refused legacy database was modified (%v)", rerr)
	}
}

// ── EXISTING CLI DATA IS NAMED, NOT STRANDED ────────────────────────────────
//
// Switching to the app's database silently would strand whatever the cli-local
// store holds — the same defect pointed the other way. It is not migrated (a
// merge of two independent SQLite histories needs conflict rules a correctness
// fix has no business inventing) so it is REPORTED.
func TestGH1448_ExistingCLIDataIsNamedWhenTheAppsDatabaseWins(t *testing.T) {
	home := withHome(t)

	appPath := appDBPath()
	if err := os.MkdirAll(filepath.Dir(appPath), 0o755); err != nil {
		t.Fatalf("make app data dir: %v", err)
	}
	if err := os.WriteFile(appPath, []byte("app"), 0o644); err != nil {
		t.Fatalf("plant the app database: %v", err)
	}
	local := filepath.Join(home, ".skrptiq", "skrptiq.db")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatalf("make cli dir: %v", err)
	}
	if err := os.WriteFile(local, []byte("cli rows here"), 0o644); err != nil {
		t.Fatalf("plant the cli database: %v", err)
	}

	choice, err := ResolveDB()
	if err != nil {
		t.Fatalf("ResolveDB: %v", err)
	}
	if choice.Source != DBSourceAppShared || choice.Path != appPath {
		t.Fatalf("expected the app's database to win, got source=%q path=%q",
			choice.Source, choice.Path)
	}
	if len(choice.Notices) == 0 {
		t.Fatal("cli-local data exists and was not mentioned — stranding it silently " +
			"is the same defect pointed the other way")
	}
	joined := strings.Join(choice.Notices, " ")
	if !strings.Contains(joined, local) {
		t.Errorf("the notice does not name the cli database being left behind: %q", joined)
	}
	if !strings.Contains(joined, "--db-path") {
		t.Errorf("the notice does not say how to reach it: %q", joined)
	}

	// AND THE CONTROL: with no cli-local data, there is nothing to report.
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove cli database: %v", err)
	}
	quiet, err := ResolveDB()
	if err != nil {
		t.Fatalf("ResolveDB: %v", err)
	}
	if len(quiet.Notices) != 0 {
		t.Errorf("notices = %v with no cli-local data; this must be the silent case, "+
			"or every normal run nags", quiet.Notices)
	}
}

// An empty cli-local file is not "data" — a zero-byte database holds no rows and
// reporting it would be noise on a first run.
func TestGH1448_AnEmptyCLIDatabaseIsNotReportedAsStrandedData(t *testing.T) {
	home := withHome(t)

	appPath := appDBPath()
	_ = os.MkdirAll(filepath.Dir(appPath), 0o755)
	if err := os.WriteFile(appPath, []byte("app"), 0o644); err != nil {
		t.Fatalf("plant the app database: %v", err)
	}
	local := filepath.Join(home, ".skrptiq", "skrptiq.db")
	_ = os.MkdirAll(filepath.Dir(local), 0o755)
	if err := os.WriteFile(local, nil, 0o644); err != nil {
		t.Fatalf("plant an empty cli database: %v", err)
	}

	choice, err := ResolveDB()
	if err != nil {
		t.Fatalf("ResolveDB: %v", err)
	}
	if len(choice.Notices) != 0 {
		t.Errorf("notices = %v for a zero-byte cli database", choice.Notices)
	}
}
