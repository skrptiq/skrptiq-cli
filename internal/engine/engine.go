// Package engine provides the CLI's interface to the shared skrptiq engine.
// It opens the shared database at ~/.skrptiq/skrptiq.db and exposes
// convenience methods for querying nodes, profiles, connections, and runs.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	exec "github.com/skrptiq/engine/execution"
	"github.com/skrptiq/engine/hubapi"
	"github.com/skrptiq/engine/llm"
	"github.com/skrptiq/engine/storage"
	"github.com/skrptiq/engine/workspace"

	"github.com/skrptiq/skrptiq-cli/internal/toolobject"
)

// ── The workspace root: ONE key, and why this constant exists (GH#1346) ─────
//
// `WORKSPACE_PATH` is the estate's key for the workspace root. It is READ in
// eight engine places — `execution/shell.go` (the working directory for shell
// steps), `execution/step.go` twice, `execution/destinations.go` (the workspace
// root destination paths resolve against), `llm/working_dir.go`, and three
// `engine-lib` callers — and WRITTEN by the desktop app in five production
// places (`ipc-workspace.ts` four times, `hub/starter-kit.ts` once).
//
// cli wrote `workspacePath` instead, for every release up to this one. Nothing
// in the estate read that key except cli's own startup and its `/config show`,
// so `/workspace set` changed this process's directory, reported success, and
// left every engine consumer — including cli's OWN file-destination resolution,
// which reads `WORKSPACE_PATH` — pointing at whatever the desktop app last set.
// A CLI-only user could not set it at all. That is GH#1346.
//
// The settings table makes no allowance for a near-miss: `GetSettingResult` is
// `SELECT value FROM settings WHERE key = ?`, exact match, no normalisation.
// So the fix is not a lookup that tries both — it is ONE spelling, named here,
// used by every cli reader and writer, with a drift guard asserting the dead key
// appears nowhere else.
const SettingWorkspacePath = "WORKSPACE_PATH"

// legacyWorkspacePathKey is the key cli wrote before GH#1346.
//
// DELETE IT, AND `AdoptLegacyWorkspacePath` WITH IT, when no supported cli
// release still writes it — the mechanical check is that `workspacePath`
// appears nowhere in `internal/` but here. It is named rather than inlined so
// the thing to delete is a symbol with one reference, not a string to go
// hunting for.
const legacyWorkspacePathKey = "workspacePath"

// AdoptLegacyWorkspacePath moves a pre-GH#1346 workspace setting onto the
// canonical key and returns the workspace root now in effect ("" if none).
//
// It is a one-shot migration, not a fallback: it always removes the legacy key,
// so the second call has nothing to do and the code is dead weight rather than a
// second authority. There is deliberately no read path that consults the legacy
// key — a reader that tries two spellings is the drift this fixes.
//
// THE CANONICAL VALUE WINS WHEN BOTH EXIST, and that is the whole decision here.
// A machine with both keys set has run the desktop app, so `WORKSPACE_PATH` is a
// value the engine has actually been honouring, while `workspacePath` is one it
// never read. Preferring the stale key would change where shell steps run on the
// strength of a setting that never took effect.
func (a *App) AdoptLegacyWorkspacePath() string {
	canonical := a.DB.GetSetting(SettingWorkspacePath)
	legacy := a.DB.GetSetting(legacyWorkspacePathKey)

	if legacy == "" {
		return canonical
	}
	if canonical == "" {
		// The user set a workspace in cli and it never reached the engine.
		// Honour it now; a failed write leaves the legacy key in place so the
		// next start tries again rather than losing the value.
		if err := a.DB.SetSetting(SettingWorkspacePath, legacy); err != nil {
			return canonical
		}
		canonical = legacy
	}
	_ = a.DB.RemoveSetting(legacyWorkspacePathKey)
	return canonical
}

// UnknownProgressEventLine is the ONE phrasing for an `exec.ProgressEvent.Type`
// this build cannot render (GH#1370).
//
// WHY A FUNCTION AND NOT THREE STRINGS. Three renderers switch on the event type —
// `cli/run.go`, and two in `app/app.go` — and a second spelling of one decision is
// the drift this estate retires. The channel differs per caller (stderr for the
// CLI, the TUI's scrollback for the other two) and the SENTENCE does not, so the
// sentence lives here and each site renders it its own way.
//
// IT FOLLOWS `cli/destinations.go`'s EXISTING WORDING rather than inventing a
// second form, and its comment is the argument for saying anything at all:
//
//	"A pending type this build does not know. Say so rather than drop it: an
//	unhandled pending result is the silence this whole change exists to
//	prevent, and a new type must not inherit it."
//
// Same decision, three call sites that predated it. An unknown event rendered
// NOTHING — no line, no placeholder, no indication something happened and was
// dropped — so the engine gaining an event type made the renderer silently behind
// it, which nobody could see.
//
// IT IS NOT A REFUSAL AND MUST NOT BECOME ONE. This decides no verdict: a run must
// not fail because the renderer is behind the engine. Naming it is the whole fix.
func UnknownProgressEventLine(eventType string) string {
	return fmt.Sprintf(
		"⊘ progress event %q is not one this build knows how to render, so nothing was "+
			"shown for it. The run itself is unaffected — this is the renderer being behind "+
			"the engine, and the run's own record is unchanged.", eventType)
}

// ── Database resolution (GH#1448) ───────────────────────────────────────────
//
// WHAT WAS WRONG, because the shape of it is the lesson. This resolved the
// desktop app's database as `…/Application Support/skrptiq/data/skrptiq.db` and
// silently fell back to `~/.skrptiq/skrptiq.db` when it was absent.
//
// THREE DEFECTS IN ONE FUNCTION:
//
//  1. THE FILENAME WAS NEVER RIGHT. The app opens
//     `path.join(app.getPath("userData"), "data", "engine.db")`
//     (`electron-app/src/main/engine.ts:592`). `skrptiq.db` at that location is
//     the PRE-MIGRATION sql.js database — the shared engine names it only in
//     `storage.FindOldDBPath()`, whose job is finding data to migrate AWAY from.
//     So "check the desktop app's location first (shared DB)" never once
//     succeeded on a machine running the current engine.
//
//  2. FINDING IT WOULD HAVE BEEN WORSE THAN MISSING IT. If that file does exist
//     it is an un-migrated sql.js database with a different schema, and the old
//     code would have opened it and treated it as the app's live store. The
//     SUCCESS path of that check was the dangerous one.
//
//  3. IT WAS macOS-ONLY. One hardcoded `Library/Application Support`, so on
//     Linux and Windows the shared-database check could not even be attempted
//     and the fallback took every user. Not theoretical: beta.81 shipped Linux
//     and Windows installers.
//
// AND THE SILENT FALLBACK IS THE REAL DEFECT. A wrong path that FAILED would
// have been caught the first time anyone ran `skrptiq stats`. Instead the
// canonical path missed, the fallback succeeded, and the user got a plausible
// answer from the wrong database — self-ratifying, because `~/.skrptiq/skrptiq.db`
// exists precisely because cli created it. This project's own principle:
// "No silent divergence safety nets. A fallback to a parallel implementation
// when the canonical path fails MASKS the failure and produces silently-different
// output. Fail loud instead."
//
// ── WHERE THE PER-PLATFORM PATHS COME FROM, AND WHAT IS NOT ESTABLISHED ─────
//
// The three roots mirror `storage.FindOldDBPath()` in the shared engine, which
// is the in-estate authority: it covers all three platforms and is used by the
// engine the app itself runs. Cross-checked three ways — the app opens
// `userData/data/engine.db` (engine.ts:592); the app's `package.json` name is
// `skrptiq`, which is what Electron appends to appData for `userData`; and the
// directory that exists on the development machine is
// `~/Library/Application Support/skrptiq/data/engine.db`.
//
// NOT ESTABLISHED, and deliberately not guessed: whether Electron's appData
// honours `XDG_CONFIG_HOME` or `%APPDATA%` when they point somewhere
// non-default. Electron's shipped typings document the path NAMES and not their
// platform defaults, so there was no local source for it. Re-implementing that
// from memory could send cli looking where the app never writes — the exact
// class of bug being fixed here.
//
//	**That residual risk is survivable only because of the loud half: if the
//	app's database is not found, cli SAYS SO and names what it opened instead.
//	A missed path is now reported rather than masked, which is why the notice
//	matters more than the path.**

// DBSource says which database was opened.
type DBSource string

const (
	// DBSourceAppShared is the desktop app's database — the shared-database case.
	DBSourceAppShared DBSource = "app"
	// DBSourceCLILocal is cli's own database, used when the app's is absent.
	DBSourceCLILocal DBSource = "cli"
)

// ErrLegacyAppDB reports a pre-migration sql.js database at the app's location.
// It is a MIGRATION condition, not a shared-database hit, and it is refused
// rather than opened: its schema is not this engine's.
var ErrLegacyAppDB = errors.New("the desktop app's data directory holds a pre-migration database")

// DBChoice records which database was resolved and everything the user must be
// told about it. Notices is empty ONLY in the clean shared-database case.
type DBChoice struct {
	Path    string
	Source  DBSource
	AppPath string
	Notices []string
}

// appUserDataDir returns the desktop app's userData directory for this platform.
// Mirrors storage.FindOldDBPath()'s roots; see the note above on what is and is
// not established about Electron's path resolution.
func appUserDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return appUserDataDirFor(runtime.GOOS, home)
}

// appUserDataDirFor is appUserDataDir with the platform and home passed in.
//
// SPLIT OUT SO ALL THREE PLATFORMS CAN BE TESTED, not just the one the suite
// happens to run on. The previous version switched on `runtime.GOOS` inline,
// which is exactly why its macOS-only hardcoding survived: there was no way to
// assert the Linux or Windows branch, so there was nothing to notice when they
// did not exist.
func appUserDataDirFor(goos, home string) string {
	if home == "" {
		return ""
	}
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "skrptiq")
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", "skrptiq")
	default:
		// Linux and other unix. `.config` is the XDG default.
		return filepath.Join(home, ".config", "skrptiq")
	}
}

// appDBPath is the database the desktop app actually opens.
func appDBPath() string {
	dir := appUserDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "data", "engine.db")
}

// legacyAppDBPath is the pre-migration sql.js database. Detected to be REFUSED,
// never opened.
func legacyAppDBPath() string {
	dir := appUserDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "data", "skrptiq.db")
}

// cliLocalDBPath is cli's own database, for users without the desktop app.
func cliLocalDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".skrptiq", "skrptiq.db")
}

// ResolveDB decides which database to open and what to tell the user.
//
// ORDER AND ITS REASONS:
//  1. the app's `engine.db` — the shared-database case, and the only silent one.
//  2. a legacy `skrptiq.db` at the app's location — REFUSED with ErrLegacyAppDB.
//  3. cli's own database — legitimate, and ANNOUNCED.
//
// EXISTING CLI DATA IS NAMED, NOT MIGRATED, and that is a deliberate choice.
// When the app's database is used while a CLI-local one also holds rows, those
// rows are not silently stranded — the path and size are reported so the user
// can reach them with --db-path. Merging two SQLite databases with independent
// histories needs conflict rules that a correctness fix has no business
// inventing, and doing it silently would be this same defect pointed the other
// way: a plausible result from data the user never agreed to move.
func ResolveDB() (DBChoice, error) {
	appPath := appDBPath()
	if appPath == "" {
		return DBChoice{}, fmt.Errorf("cannot find home directory — unable to locate database")
	}

	choice := DBChoice{AppPath: appPath}

	if _, err := os.Stat(appPath); err == nil {
		choice.Path = appPath
		choice.Source = DBSourceAppShared
		// Shared-database case. The one notice that can still apply: CLI-local
		// data that is now unreachable without --db-path.
		if local := cliLocalDBPath(); local != "" && local != appPath {
			if fi, serr := os.Stat(local); serr == nil && fi.Size() > 0 {
				choice.Notices = append(choice.Notices, fmt.Sprintf(
					"using the desktop app's database; a separate cli database at %s (%d bytes) "+
						"is NOT being used and was not migrated — open it with --db-path %s if you need it",
					local, fi.Size(), local))
			}
		}
		return choice, nil
	}

	// A legacy sql.js database at the app's location is refused, not opened.
	if legacy := legacyAppDBPath(); legacy != "" {
		if _, err := os.Stat(legacy); err == nil {
			return DBChoice{AppPath: appPath}, fmt.Errorf(
				"%w: %s\n\n"+
					"  That file is the pre-migration sql.js database, not the engine's store, so its\n"+
					"  schema is not one this binary can read. It is refused rather than opened.\n\n"+
					"  Open the desktop app once to migrate it — the app writes %s — or point cli at a\n"+
					"  database explicitly with --db-path.",
				ErrLegacyAppDB, legacy, appPath)
		}
	}

	local := cliLocalDBPath()
	if local == "" {
		return DBChoice{}, fmt.Errorf("cannot find home directory — unable to locate database")
	}
	choice.Path = local
	choice.Source = DBSourceCLILocal
	choice.Notices = append(choice.Notices, fmt.Sprintf(
		"the desktop app's database was not found at %s, so cli is using its own database at %s. "+
			"These are SEPARATE stores: workflows and runs here will not appear in the app.",
		appPath, local))
	return choice, nil
}

// DefaultDBPath returns the path ResolveDB would open.
//
// IT DISCARDS THE NOTICES, so it must not be used to open a database — the
// notices are the point of GH#1448. Open() calls ResolveDB directly. This
// remains for callers that only need a location to display.
func DefaultDBPath() string {
	choice, err := ResolveDB()
	if err != nil {
		return ""
	}
	return choice.Path
}

// App is the CLI's handle to the engine.
type App struct {
	DB  *storage.DB
	Hub *hubapi.Client
	// DBInfo records WHICH database was opened and why (GH#1448). Zero-valued
	// when the caller supplied an explicit path, because then there was no
	// resolution to report.
	DBInfo DBChoice
}

// Open opens the engine database at the given path.
// If path is empty, the database is resolved by ResolveDB and anything the user
// must be told about that choice is written to stderr before it is opened.
func Open(path string) (*App, error) {
	var choice DBChoice
	if path == "" {
		// ResolveDB, NOT DefaultDBPath: the notices and the legacy refusal are the
		// whole of GH#1448, and DefaultDBPath throws both away.
		var err error
		choice, err = ResolveDB()
		if err != nil {
			return nil, err
		}
		path = choice.Path

		// LOUD, to stderr, before anything is opened. A library writing to stderr
		// is a trade made on purpose: the defect being fixed was silence, and a
		// notice a caller must remember to print is a notice that goes unprinted.
		// stdout is left clean so `--json` and pipes are unaffected.
		for _, n := range choice.Notices {
			fmt.Fprintf(os.Stderr, "  ⚠ %s\n", n)
		}
	}
	if path == "" {
		return nil, fmt.Errorf(
			"cannot find home directory — unable to locate database\n\n" +
				"  Try: run with --db-path /path/to/skrptiq.db to specify the database location")
	}

	// Ensure parent directory exists for standalone mode.
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf(
			"cannot create data directory: %s\n\n"+
				"  Check that you have write permission to this location.\n"+
				"  Try: mkdir -p %s\n\n"+
				"  Detail: %w", dir, dir, err)
	}

	db, err := storage.Open(path)
	if err != nil {
		return nil, fmt.Errorf(
			"cannot open database: %s\n\n"+
				"  Common causes:\n"+
				"  • The database is locked by the desktop app — close it and retry\n"+
				"  • The file is corrupted — delete it and re-import from the hub\n"+
				"  • Wrong path — use --db-path to point to the correct file\n\n"+
				"  Detail: %w", path, err)
	}
	return &App{
		DB:     db,
		Hub:    hubapi.NewClient(db),
		DBInfo: choice,
	}, nil
}

// Close closes the database connection.
func (a *App) Close() error {
	if a.DB != nil {
		return a.DB.Close()
	}
	return nil
}

// Workflows returns all nodes of type "workflow".
func (a *App) Workflows() ([]storage.Node, error) {
	nodes, err := a.DB.GetAllNodes()
	if err != nil {
		return nil, err
	}
	var workflows []storage.Node
	for _, n := range nodes {
		if n.Type == "workflow" {
			workflows = append(workflows, n)
		}
	}
	return workflows, nil
}

// Skills returns all nodes of type "skill".
func (a *App) Skills() ([]storage.Node, error) {
	nodes, err := a.DB.GetAllNodes()
	if err != nil {
		return nil, err
	}
	var skills []storage.Node
	for _, n := range nodes {
		if n.Type == "skill" {
			skills = append(skills, n)
		}
	}
	return skills, nil
}

// NodesByType returns all nodes matching the given type.
func (a *App) NodesByType(nodeType string) ([]storage.Node, error) {
	nodes, err := a.DB.GetAllNodes()
	if err != nil {
		return nil, err
	}
	var filtered []storage.Node
	for _, n := range nodes {
		if n.Type == nodeType {
			filtered = append(filtered, n)
		}
	}
	return filtered, nil
}

// Profiles returns all profiles.
func (a *App) Profiles() ([]storage.Profile, error) {
	return a.DB.GetAllProfiles()
}

// ActiveProfile returns the active profile of a given type (e.g. "voice", "audience").
func (a *App) ActiveProfile(profileType string) (*storage.Profile, error) {
	profiles, err := a.DB.GetAllProfiles()
	if err != nil {
		return nil, err
	}
	for _, p := range profiles {
		if p.Type == profileType && p.IsActive == 1 {
			return &p, nil
		}
	}
	return nil, nil
}

// Connections returns all connections.
func (a *App) Connections() ([]storage.Connection, error) {
	return a.DB.GetAllConnections()
}

// MCPServers returns all connections of type "mcp-server".
func (a *App) MCPServers() ([]storage.Connection, error) {
	return a.DB.GetConnectionsByType("mcp-server")
}

// Providers returns all connections of type "llm-provider".
func (a *App) Providers() ([]storage.Connection, error) {
	return a.DB.GetConnectionsByType("llm-provider")
}

// Tags returns all tags.
func (a *App) Tags() ([]storage.Tag, error) {
	return a.DB.GetAllTags()
}

// FindNodeByTitle finds a node by title (case-insensitive).
func (a *App) FindNodeByTitle(title string) (*storage.Node, error) {
	nodes, err := a.DB.GetAllNodes()
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(title)
	for _, n := range nodes {
		if strings.ToLower(n.Title) == lower {
			return &n, nil
		}
	}
	return nil, nil
}

// SearchNodes finds nodes whose title contains the query.
func (a *App) SearchNodes(query string) ([]storage.Node, error) {
	nodes, err := a.DB.GetAllNodes()
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(query)
	var results []storage.Node
	for _, n := range nodes {
		if strings.Contains(strings.ToLower(n.Title), lower) {
			results = append(results, n)
		}
	}
	return results, nil
}

// HubImports returns all hub imports.
func (a *App) HubImports() ([]storage.HubImport, error) {
	return a.DB.GetAllHubImports()
}

// Setting returns a setting value by key.
func (a *App) Setting(key string) string {
	return a.DB.GetSetting(key)
}

// ExecutionSummary is a lightweight execution record for listing.
type ExecutionSummary struct {
	ID            string
	WorkflowTitle string
	Status        string
	TotalTokens   int
	StartedAt     string
	CompletedAt   *string
	Error         *string
}

// ListExecutions returns recent executions with workflow titles.
func (a *App) ListExecutions(limit int) ([]ExecutionSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := a.DB.Query(
		`SELECT e.id, COALESCE(n.title, e.workflow_node_id), e.status, e.total_tokens, e.started_at, e.completed_at, e.error
		 FROM executions e
		 LEFT JOIN nodes n ON n.id = e.workflow_node_id
		 ORDER BY e.started_at DESC
		 LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []ExecutionSummary
	for rows.Next() {
		var s ExecutionSummary
		if err := rows.Scan(&s.ID, &s.WorkflowTitle, &s.Status, &s.TotalTokens, &s.StartedAt, &s.CompletedAt, &s.Error); err != nil {
			return nil, err
		}
		results = append(results, s)
	}
	return results, nil
}

// RunDetail is a full execution record with resolved titles.
type RunDetail struct {
	ID             string
	WorkflowNodeID string // GH#873 — lets run views BuildPlan to recover builtin ops
	WorkflowTitle  string
	Status         string
	TotalTokens    int
	StartedAt      string
	CompletedAt    *string
	Error          *string
	Steps          []StepDetail
}

// StepDetail is a step with its node title resolved.
type StepDetail struct {
	Position  int
	NodeTitle string
	Status    string
	Provider  string
	Model     string
	Output    string
	Error     string
	StartedAt string
	Duration  string
	// GH#873 / K-057 — set for node-less builtin steps: the read-only ToolObject
	// the run surfaces render. nil for authorable-node steps. Derived once here so
	// text, --json, and the interactive views share one derivation (K-049).
	ToolObject *toolobject.ToolObject `json:"toolObject,omitempty"`
	// GH#1467 — the route decision the engine recorded for a CONTRACTED step when it ran (which
	// alternative, every alternative's verdict, the objective and its scopes, what decided it), in
	// the engine's own shape so cli and app cannot disagree about it. nil for a step that did not
	// route; RouteUnreadable is set instead when a record exists but does not decode.
	Route           *exec.RouteDecision `json:"route,omitempty"`
	RouteUnreadable string              `json:"routeUnreadable,omitempty"`
}

// GetRunDetail returns a full execution with resolved node titles and steps.
func (a *App) GetRunDetail(id string) (*RunDetail, error) {
	exec, err := a.DB.GetExecution(id)
	if err != nil {
		return nil, err
	}

	// Resolve workflow title.
	wfTitle := exec.WorkflowNodeID
	if node, err := a.DB.GetNode(exec.WorkflowNodeID); err == nil && node != nil {
		wfTitle = node.Title
	}

	// Global, not scoped: GH#1041 split the two so a project surface cannot
	// read another project's run contents. The CLI has no project surface —
	// this is a run the user just started or asked to see — so there is no
	// grant for a ScopedReader to derive and the global reader is the honest
	// call, not a fallback.
	steps, err := a.DB.GetStepsByExecutionGlobal(id)
	if err != nil {
		return nil, err
	}

	// Build node title cache.
	nodeCache := make(map[string]string)
	for _, s := range steps {
		if _, ok := nodeCache[s.NodeID]; !ok {
			if node, err := a.DB.GetNode(s.NodeID); err == nil && node != nil {
				nodeCache[s.NodeID] = node.Title
			} else {
				nodeCache[s.NodeID] = s.NodeID
			}
		}
	}

	// GH#873 — recover node-less builtin ops by correlating run steps to the
	// workflow plan (best-effort; a drifted/missing plan just yields a generic
	// builtin object, never a crash).
	reg := toolobject.NewRegistry()
	var builtinsByPos map[int]toolobject.ToolObject
	if plan, perr := a.BuildPlan(exec.WorkflowNodeID); perr == nil {
		builtinsByPos = reg.ByPosition(plan)
	}

	var details []StepDetail
	for _, s := range steps {
		d := StepDetail{
			Position:  s.Position,
			NodeTitle: nodeCache[s.NodeID],
			Status:    s.Status,
		}
		if s.Provider != nil {
			d.Provider = *s.Provider
		}
		if s.Model != nil {
			d.Model = *s.Model
		}
		if s.Output != nil {
			d.Output = *s.Output
		}
		if s.Error != nil {
			d.Error = *s.Error
		}
		if s.StartedAt != nil {
			d.StartedAt = *s.StartedAt
		}
		if s.StartedAt != nil && s.CompletedAt != nil {
			d.Duration = formatDuration(*s.StartedAt, *s.CompletedAt)
		}
		if obj, ok := reg.ForRunStep(builtinsByPos, d.Position, d.Provider, d.Model); ok {
			d.ToolObject = &obj
		}
		d.Route, d.RouteUnreadable = DecodeRoute(s.RouteDecision)
		details = append(details, d)
	}

	return &RunDetail{
		ID:             exec.ID,
		WorkflowNodeID: exec.WorkflowNodeID,
		WorkflowTitle:  wfTitle,
		Status:         exec.Status,
		TotalTokens:    exec.TotalTokens,
		StartedAt:      exec.StartedAt,
		CompletedAt:    exec.CompletedAt,
		Error:          exec.Error,
		Steps:          details,
	}, nil
}

// FindRunByPrefix finds a run whose ID starts with the given prefix.
func (a *App) FindRunByPrefix(prefix string) (*string, error) {
	rows, err := a.DB.Query(
		`SELECT id FROM executions WHERE id LIKE ? ORDER BY started_at DESC LIMIT 1`,
		prefix+"%",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if rows.Next() {
		var id string
		rows.Scan(&id)
		return &id, nil
	}
	return nil, nil
}

func formatDuration(start, end string) string {
	t1, err1 := time.Parse(time.RFC3339, start)
	t2, err2 := time.Parse(time.RFC3339, end)
	if err1 != nil || err2 != nil {
		return ""
	}
	d := t2.Sub(t1)
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// GetRunDelivery returns GH#1195's headline and element list for a run.
//
// It calls storage.GetExecutionFull directly — cli holds *storage.DB and needs no FFI, which is
// why E1 populates the delivery fields inside that method rather than in the cgo layer. A
// computation in `cmd/engine-lib/` would hand this call a struct with empty delivery fields and
// `skrptiq show run` would have nothing to render (GH#1197 requirement 5.1).
func (a *App) GetRunDelivery(executionID string) (*storage.RunDelivery, error) {
	full, err := a.DB.GetExecutionFull(executionID)
	if err != nil {
		return nil, err
	}
	return &full.Delivery, nil
}

// GetSteps returns all steps for an exec. Global reader — see GetRunDetail
// above for why the CLI has no scoped alternative to choose.
func (a *App) GetSteps(executionID string) ([]storage.ExecutionStep, error) {
	return a.DB.GetStepsByExecutionGlobal(executionID)
}

// SetActiveProfile sets a profile as active for its type.
func (a *App) SetActiveProfile(id, profileType string) error {
	return a.DB.SetActiveProfile(id, profileType)
}

// FindProfileByName finds a profile by name (case-insensitive).
func (a *App) FindProfileByName(name string) (*storage.Profile, error) {
	profiles, err := a.DB.GetAllProfiles()
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(name)
	for _, p := range profiles {
		if strings.ToLower(p.Name) == lower {
			return &p, nil
		}
	}
	return nil, nil
}

// ResolveProvider returns a configured LLM provider based on settings.
// Falls back to claude-cli if no provider is configured.
func (a *App) ResolveProvider() (llm.Provider, string, error) {
	providerName := a.DB.GetSetting("defaultProvider")
	if providerName == "" {
		providerName = "claude-cli"
	}

	// Look up API key from connections.
	apiKey := ""
	if conn, err := a.DB.GetConnectionByProvider(providerName); err == nil && conn != nil {
		if conn.AuthData != nil {
			apiKey = *conn.AuthData
		}
	}

	// Also check environment variables as fallback.
	if apiKey == "" {
		switch providerName {
		case "anthropic":
			apiKey = os.Getenv("ANTHROPIC_API_KEY")
		case "openai":
			apiKey = os.Getenv("OPENAI_API_KEY")
		case "gemini":
			apiKey = os.Getenv("GOOGLE_AI_API_KEY")
		}
	}

	provider, err := llm.GetProvider(providerName, apiKey, "")
	if err != nil {
		return nil, providerName, err
	}
	return provider, providerName, nil
}

// Chat sends messages to the resolved LLM provider and streams the response.
func (a *App) Chat(ctx context.Context, messages []llm.Message, opts llm.Options, onChunk func(string)) (*llm.Response, error) {
	provider, _, err := a.ResolveProvider()
	if err != nil {
		return nil, err
	}

	// Apply default model if not set.
	if opts.Model == "" {
		opts.Model = a.DB.GetSetting("defaultModel")
	}

	return provider.Stream(ctx, messages, opts, onChunk)
}

// BuildPlan builds an execution plan for a workflow.
func (a *App) BuildPlan(workflowNodeID string) (*exec.ExecutionPlan, error) {
	return exec.BuildExecutionPlan(a.DB, workflowNodeID, nil)
}

// RunWorkflow starts a workflow execution with a progress callback.
//
// Every optional argument is nil, and each nil is a statement rather than a
// placeholder — the engine's parameter list is positional precisely so a caller
// cannot omit one silently (GH#1072, ENGINE-CONTRACT.md §6), so they are named
// here instead of left as an anonymous run of nils.
//
// projectAuthority in particular: nil means NO project, which is the engine's
// documented common case and the only case the CLI has. The CLI has no project
// concept anywhere — it never resolves an authority, so it has none to present,
// and inventing one would be a claim of attribution it cannot support. If the
// CLI ever gains projects, this is the line that must change, and it has to
// come from storage.ResolveAuthority: a zero-value Authority is invalid by
// construction and the engine rejects it.
// RunConfig is what the CALLER declares about itself for one run. GH#1221.
//
// The zero value is the safe one — non-interactive, nobody listening — which
// mirrors `exec.RunOptions.Interactive`'s own rule: a caller that forgets gets a
// loud refusal, never a prompt blocking in something unattended.
//
// Interactive and OnDestinations are ONE decision, not two, and that is the whole
// lesson of this change. Declaring Interactive alone flips `clipboard`
// destinations from a refusal with a reason into `HostPending` — and a pending
// result nobody completes is the silence GH#1203 exists to remove. So a caller
// that sets Interactive MUST hand over a handler that resolves every pending
// type; `cliDestinationHandler` is the one that does.
type RunConfig struct {
	Interactive    bool
	OnDestinations func([]exec.DestinationResult)
	// GH#1467 — the RUN scope of the routing objective (limits + tiebreak) for contracted steps.
	// nil leaves RunOptions.Objective nil, which is exactly the call made before this field existed.
	Objective *exec.ObjectiveSpec
}

// RunWorkflow runs a workflow. cfg declares what the caller can do; pass the zero
// value for an unattended caller.
func (a *App) RunWorkflow(ctx context.Context, workflowID string, inputs map[string]string, onProgress exec.ProgressCallback, cfg RunConfig) (string, error) {
	return exec.RunWorkflow(
		ctx,
		a.DB,
		workflowID,
		inputs,
		onProgress,
		nil, // workflowProviderOverride — the CLI resolves providers from settings
		nil, // stepProviderOverrides
		nil, // stepContextOverrides
		nil, // triggerSource — a direct CLI run is not a delegated trigger
		nil, // projectAuthority — no project; see above
		// runOptions — no run-secrets (matching ResumeExecution below), but
		// GH#1221 threads the caller's declaration through: a TTY run can be
		// asked for a destination, and the handler completes what the engine
		// could not do itself.
		&exec.RunOptions{
			Interactive:    cfg.Interactive,
			OnDestinations: cfg.OnDestinations,
			Objective:      cfg.Objective,
		},
	)
}

// PlanRoutes reports whether any step in the plan is ROUTED. The engine's switch is `contract:` —
// a contracted skill is selected under the objective, recorded and output-checked even with a
// single alternative (GH#1463 PR 2 review, app 123135a); an uncontracted step never is. Mirrors
// ExecuteStep's own condition, `step.Contract != nil`, rather than a count of alternatives. Loop
// bodies and verifiers count: they run through the same step executor. An objective on a plan for
// which this is false changes nothing, and the caller says so rather than accepting a limit that
// did nothing.
func PlanRoutes(plan *exec.ExecutionPlan) bool {
	if plan == nil {
		return false
	}
	routed := func(s *exec.PlannedStep) bool { return s != nil && s.Contract != nil }
	for _, g := range plan.PositionGroups {
		for i := range g.Steps {
			if routed(&g.Steps[i]) {
				return true
			}
		}
		if g.LoopBlock != nil {
			for i := range g.LoopBlock.Body {
				if routed(&g.LoopBlock.Body[i]) {
					return true
				}
			}
			if routed(g.LoopBlock.VerifierStep) {
				return true
			}
		}
	}
	return false
}

// DecodeRoute reads a persisted execution_steps.route_decision.
//
// Three states, kept apart: nil raw → (nil, "") — the step is UNCONTRACTED (migration 039: NULL is
// the zero-tax path; a contracted step writes a record even with one alternative); a readable record →
// (decision, ""); a record that does not decode → (nil, reason). The last is NOT collapsed into the
// first: an unreadable decision reported as "uncontracted" would be a false statement about the run.
func DecodeRoute(raw *string) (*exec.RouteDecision, string) {
	if raw == nil || *raw == "" {
		return nil, ""
	}
	var d exec.RouteDecision
	if err := json.Unmarshal([]byte(*raw), &d); err != nil {
		return nil, fmt.Sprintf("a route decision was recorded but cannot be read: %v", err)
	}
	return &d, ""
}

// StepRoute returns the route decision recorded for one step of an execution, read through the
// engine's own step reader (the same one the run views use) rather than a second query.
func (a *App) StepRoute(executionID, stepID string) (*exec.RouteDecision, string, error) {
	steps, err := a.DB.GetStepsByExecutionGlobal(executionID)
	if err != nil {
		return nil, "", err
	}
	for _, s := range steps {
		if s.ID == stepID {
			d, unreadable := DecodeRoute(s.RouteDecision)
			return d, unreadable, nil
		}
	}
	return nil, "", fmt.Errorf("step %s not found in execution %s", stepID, executionID)
}

// ResumeExecution resumes a paused execution with gate input.
func (a *App) ResumeExecution(ctx context.Context, executionID string, gateInput string, onProgress exec.ProgressCallback) (string, error) {
	// runOptions is nil: the CLI threads no run-secrets on RUN either (see
	// RunWorkflow above — all RunOptions args nil), so resume resolves
	// secrets identically. No #761-equivalent resume-secrets bug here.
	return a.ResumeExecutionWithObjective(ctx, executionID, gateInput, onProgress, nil)
}

// ResumeExecutionWithObjective resumes with the run's routing objective (GH#1467), so a contracted
// step AFTER a gate is routed under the same limits the run started with. nil is exactly
// ResumeExecution. KNOWN ENGINE GAP at app f5299ae/1e244d0: exec.ResumeExecution does not yet copy
// RunOptions.Objective into the resumed context, so post-gate routing currently falls back to the
// step/default scopes — and the recorded decision says so in its scopes. Threaded here so the CLI is
// correct the moment the engine reads it; flagged on GH#1467.
func (a *App) ResumeExecutionWithObjective(ctx context.Context, executionID string, gateInput string, onProgress exec.ProgressCallback, objective *exec.ObjectiveSpec) (string, error) {
	var opts *exec.RunOptions
	if objective != nil {
		opts = &exec.RunOptions{Objective: objective}
	}
	return exec.ResumeExecution(ctx, a.DB, executionID, gateInput, onProgress, opts)
}

// ListDeps returns workspace dependencies from skrptiq.yaml in the given directory.
func (a *App) ListDeps(workspacePath string) ([]workspace.DepInfo, error) {
	return workspace.ListDeps(workspacePath, nil)
}

// StopExecution cancels a running exec.
func (a *App) StopExecution(executionID string) bool {
	return exec.StopExecution(executionID)
}

// RejectGate declines the awaiting-input gate of a paused execution: the gate
// step is marked 'skipped' and the execution ends 'cancelled'. GH#968 — the CLI
// used to call StopExecution for a rejected gate, which only cancels a
// REGISTERED RUNNING context; on a paused execution it did nothing, so the row
// stayed 'paused' forever and the run still exited 0.
func (a *App) RejectGate(executionID string, onProgress exec.ProgressCallback) error {
	return exec.RejectGate(a.DB, executionID, onProgress)
}

// ExecutionStatus returns an execution's persisted status and error message.
// GH#968 — the runner returns a nil error on a gate pause, so a caller cannot
// infer the outcome from the absence of an error; it has to read the row.
func (a *App) ExecutionStatus(executionID string) (string, string, error) {
	e, err := a.DB.GetExecution(executionID)
	if err != nil {
		return "", "", err
	}
	if e == nil {
		return "", "", fmt.Errorf("execution not found: %s", executionID)
	}
	errMsg := ""
	if e.Error != nil {
		errMsg = *e.Error
	}
	return e.Status, errMsg, nil
}
