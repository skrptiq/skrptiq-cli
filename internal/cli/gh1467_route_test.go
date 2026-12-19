package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	exec "github.com/skrptiq/engine/execution"
	"github.com/skrptiq/engine/parse"
	"github.com/skrptiq/engine/storage"
)

// GH#1467 — `skrptiq run` passes a routing objective to a CONTRACTED skill and shows which
// alternative ran and why; `show run` shows the same decision from the persisted record.
//
// THE DEMO, as a real-database test: one fixture, three limits, three outcomes, and no LLM call —
// so it is free, deterministic, and runs anywhere `go test` does. Assertions are on the engine's
// recorded decision (chosen index, decidedBy) and the exit code, not on prose.
//
// The fixture is app's own "Summarise a document" (engine/parse/gh1463_contract_test.go), stored
// the way the app stores it: parsed by the engine's parser, so contract and capabilities are
// hoisted into metadata by the same code, not hand-built here. Two adjustments, both needed to
// RUN it rather than only parse it: the built-in alternative's template emits `{"summary": …}` so
// its output satisfies the contract — the workflow binds the `document` contract input from the run input
// with `bindings: {document: {from_input: document}}` (the engine refuses an alternative that reads
// `{{input.*}}` directly, and a static `context:` value is literal) — and a stub `summarise` goes on PATH so the local tool is available.

const routedSkill = `---
type: skill
title: Summarise a document
contract:
  inputs:
    document: { type: text, required: true }
    max_words: { type: number }
  output:
    type: json
    schema:
      type: object
      required: [summary]
      properties:
        summary: { type: string }
capabilities:
  - kind: llm
    prompt_template_ref: summarise-v2
    expected_output: json
    declared: { seconds: 12, cost_usd: 0.01, quality: 4 }
  - kind: local_tool
    command: summarise
    args: ["--words", "{{step.context.max_words}}", "{{step.context.document}}"]
    expected_output: json
    declared: { seconds: 1, cost_usd: 0, quality: 2 }
  - kind: builtin
    op: local.template
    params: { template: "{\"summary\": \"built-in: {{ step.context.document }}\"}" }
    expected_output: json
    declared: { seconds: 0.1, quality: 1 }
---
Body.
`

// Index of each alternative in routedSkill, as the decision record numbers them.
const (
	altLLM     = 0
	altTool    = 1
	altBuiltin = 2
)

// setupRoutedDB stores the routed skill in a workflow, declares `summarise` in the workspace
// manifest's local_commands, and puts a stub `summarise` on PATH.
func setupRoutedDB(t *testing.T) string {
	t.Helper()
	return setupRoutedDBWith(t, routedSkill, true)
}

// setupRoutedDBWith is setupRoutedDB for any contracted skill source, with the local-command
// declaration under the caller's control.
//
// THE ALLOWLIST (app b690995). The engine admits a contracted `local_tool` alternative only if its
// command is declared in the skrpt's manifest `local_commands` — at selection
// (`not_in_local_commands`) and again in the executor. This fixture's skill has no namespace, so
// the governing manifest is the WORKSPACE one: `skrptiq.yaml` under the WORKSPACE_PATH setting.
// declareTool=false writes that manifest WITHOUT `summarise`, which is the security property: an
// undeclared tool is excluded even when it is on PATH and would otherwise win.
//
// THE PROVIDER. LLM_PROVIDER is set to a KEYED provider and no key is stored, so the LLM
// alternative is unavailable (`no_provider_key`) and cannot run at all. The engine's default,
// claude-cli, is KEYLESS — left unset, the LLM alternative would be available and could be chosen.
func setupRoutedDBWith(t *testing.T, skillSrc string, declareTool bool) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the local-tool stub is a POSIX shell script")
	}
	bin := t.TempDir()
	stub := "#!/bin/sh\necho '{\"summary\": \"local tool\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "summarise"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	// HERMETIC: no LLM call may leave this test. With an empty database the engine's default provider
	// is `claude-cli`, which shells out to `claude` — installed on a developer machine, and a real,
	// billed call. A regression that selected the LLM alternative did exactly that during mutation
	// testing (it hung on a live subprocess). These stubs make that path fail in milliseconds, free.
	refuse := "#!/bin/sh\necho 'gh1467 test stub: no LLM call is allowed from this test' >&2\nexit 97\n"
	for _, name := range []string{"claude", "ollama", "gemini", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(refuse), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	workspace := t.TempDir()
	manifestYAML := "name: summarise-demo\nversion: 0.0.1\nlocal_commands: []\n"
	if declareTool {
		manifestYAML = "name: summarise-demo\nversion: 0.0.1\nlocal_commands:\n  - command: summarise\n    purpose: summarise a document\n"
	}
	if err := os.WriteFile(filepath.Join(workspace, "skrptiq.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	nf, issue, err := parse.ParseNodeFileFromBytes([]byte(skillSrc), "skills/summarise.md", "")
	if err != nil || issue != nil {
		t.Fatalf("the fixture must parse cleanly as app's parser sees it: err=%v issue=%+v", err, issue)
	}
	meta, err := json.Marshal(nf.Metadata)
	if err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "routed.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	for k, v := range map[string]string{"WORKSPACE_PATH": workspace, "LLM_PROVIDER": "anthropic"} {
		if err := db.SetSetting(k, v); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
	}

	wfMeta := `{"execution":[{"skill":"summarise-a-document","context":{"max_words":"20"},"bindings":{"document":{"from_input":"document"}}}]}`
	if err := db.CreateNode("wf", "workflow", "Summarise WF", nil, nil, gateStrp(wfMeta), gateStrp("summarise-wf"), nil); err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	if err := db.CreateNode("sk", "skill", nf.Title, nil, gateStrp(nf.Content), gateStrp(string(meta)), gateStrp("summarise-a-document"), nil); err != nil {
		t.Fatalf("create skill: %v", err)
	}
	if err := db.CreateEdge("e1", "wf", "sk", "uses", gateIntp(1)); err != nil {
		t.Fatalf("create edge: %v", err)
	}
	if err := db.CreateNode("pr", "prompt", "Summarise v2", nil, gateStrp("Summarise {{step.context.document}} as JSON."), nil, gateStrp("summarise-v2"), nil); err != nil {
		t.Fatalf("create prompt: %v", err)
	}
	return dbPath
}

type routedRunJSON struct {
	ExecutionID string      `json:"executionId"`
	Status      string      `json:"status"`
	Output      string      `json:"output"`
	Error       string      `json:"error"`
	Routes      []stepRoute `json:"routes"`
}

// runRouted runs the fixture through the real `skrptiq run` entry point with --json.
func runRouted(t *testing.T, dbPath string, flags ...string) (int, routedRunJSON, string) {
	t.Helper()
	args := append([]string{"--json", "--non-interactive", "--input", "document=the quarterly report"}, flags...)
	args = append(args, "Summarise WF")
	var code int
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { code = Run(args, dbPath) })
	})
	var out routedRunJSON
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("run --json did not emit JSON (%v):\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	return code, out, stderr
}

func onlyRoute(t *testing.T, out routedRunJSON, stderr string) *exec.RouteDecision {
	t.Helper()
	if len(out.Routes) != 1 || out.Routes[0].Route == nil {
		t.Fatalf("want exactly one recorded route decision, got %+v\nstderr: %s", out.Routes, stderr)
	}
	return out.Routes[0].Route
}

// RUN 1 — no limits, tiebreak speed: the built-in (0.1s) wins on speed.
func TestGH1467_Demo1_TiebreakSpeedChoosesBuiltin(t *testing.T) {
	db := setupRoutedDB(t)
	code, out, stderr := runRouted(t, db, "--tiebreak", "speed")
	d := onlyRoute(t, out, stderr)
	if code != ExitOK || d.Chosen != altBuiltin || d.DecidedBy != "tiebreak:speed" {
		t.Fatalf("exit %d chosen %d decidedBy %q; want 0, built-in (%d), tiebreak:speed\nstderr: %s", code, d.Chosen, d.DecidedBy, altBuiltin, stderr)
	}
	if !strings.Contains(out.Output, "built-in: the quarterly report") {
		t.Errorf("the chosen route's output did not reach the result: %q", out.Output)
	}
	if d.Objective.Scopes["tiebreak"] != "run" {
		t.Errorf("tiebreak scope %q, want run — the flag must arrive as the RUN scope", d.Objective.Scopes["tiebreak"])
	}
	for _, want := range []string{"Route  Summarise a document → built-in local.template", "decided by tiebreak:speed", "tiebreak speed from run"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("run output lacks %q:\n%s", want, stderr)
		}
	}
}

// RUN 2 — max cost $0, tiebreak quality: the LLM ($0.01) breaks the limit, the built-in declares no
// cost and is excluded fail-closed, and the local tool is the one survivor.
func TestGH1467_Demo2_CostLimitLeavesLocalTool(t *testing.T) {
	db := setupRoutedDB(t)
	code, out, stderr := runRouted(t, db, "--max-cost", "0", "--tiebreak", "quality")
	d := onlyRoute(t, out, stderr)
	if code != ExitOK || d.Chosen != altTool || d.DecidedBy != "limit:maxCostUsd" {
		t.Fatalf("exit %d chosen %d decidedBy %q; want 0, local tool (%d), limit:maxCostUsd\nstderr: %s", code, d.Chosen, d.DecidedBy, altTool, stderr)
	}
	if !strings.Contains(d.Alternatives[altBuiltin].Reason, "fail closed") {
		t.Errorf("the built-in must be excluded fail-closed for declaring no cost: %+v", d.Alternatives[altBuiltin])
	}
	// No key is stored for the configured provider, so the LLM is unavailable before any limit is
	// consulted — the row must say so, not blame the cost limit.
	if r := d.Alternatives[altLLM].Reason; !strings.Contains(r, "no_provider_key") {
		t.Errorf("the LLM row must read no_provider_key, got %q", r)
	}
	if !strings.Contains(out.Output, "local tool") {
		t.Errorf("the local tool's output did not reach the result: %q", out.Output)
	}
}

// RUN 3 — max 0.05s: nothing fits. Refused, non-zero, and the tradeoff table names all three.
func TestGH1467_Demo3_NothingFitsIsRefusedWithTheTradeoffs(t *testing.T) {
	db := setupRoutedDB(t)
	code, out, stderr := runRouted(t, db, "--max-seconds", "0.05")
	d := onlyRoute(t, out, stderr)
	if code == ExitOK || d.Chosen != -1 || d.DecidedBy != "none-fit" {
		t.Fatalf("exit %d chosen %d decidedBy %q; want non-zero, -1, none-fit\nstderr: %s", code, d.Chosen, d.DecidedBy, stderr)
	}
	for _, want := range []string{
		"refused — no alternative fits",
		"unavailable: no_provider_key",
		"declares 1s, over the limit of 0.05s",
		"declares 0.1s, over the limit of 0.05s",
		"max 0.05s from run",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, stderr)
		}
	}
	if !strings.Contains(out.Error, "no alternative fits") {
		t.Errorf("--json error lost the refusal: %q", out.Error)
	}
	// The error's own bullet list is not printed a second time above the table.
	if n := strings.Count(stderr, "declares 1s, over"); n != 1 {
		t.Errorf("the local tool's tradeoff appears %d times; the headline must not repeat the table:\n%s", n, stderr)
	}
}

// show run reads the PERSISTED decision: the same facts, after the run, in text and --json.
func TestGH1467_ShowRunRendersTheRecordedDecision(t *testing.T) {
	db := setupRoutedDB(t)
	_, out, _ := runRouted(t, db, "--tiebreak", "speed")

	text := captureStdout(t, func() { Show([]string{"run", out.ExecutionID}, db) })
	for _, want := range []string{"Routes", "Route  Summarise a document → built-in local.template", "decided by tiebreak:speed"} {
		if !strings.Contains(text, want) {
			t.Errorf("show run lacks %q:\n%s", want, text)
		}
	}
	steps := captureStdout(t, func() { Show([]string{"--steps", "run", out.ExecutionID}, db) })
	if !strings.Contains(steps, "decided by tiebreak:speed") {
		t.Errorf("show run --steps lacks the route:\n%s", steps)
	}

	raw := captureStdout(t, func() { Show([]string{"--json", "--steps", "run", out.ExecutionID}, db) })
	var detail struct {
		Steps []struct {
			Route *exec.RouteDecision `json:"route"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		t.Fatalf("show --json: %v\n%s", err, raw)
	}
	if len(detail.Steps) != 1 || detail.Steps[0].Route == nil || detail.Steps[0].Route.Chosen != altBuiltin {
		t.Fatalf("show --json must carry the engine's decision verbatim under route: %s", raw)
	}
}

// ZERO CHANGE FOR UNCONTRACTED RUNS. The existing gated fixture has no contracted step: no route is
// recorded, no route is printed, --json has no routes key, and a routing flag says it did nothing.
func TestGH1467_UncontractedRunIsUnchanged(t *testing.T) {
	db := setupGatedDB(t)
	run := func(extra ...string) (string, string) {
		args := append([]string{"--json", "--yes", "--non-interactive"}, extra...)
		args = append(args, "Gated WF")
		var stdout string
		stderr := captureStderr(t, func() { stdout = captureStdout(t, func() { Run(args, db) }) })
		return stdout, stderr
	}
	stdout, stderr := run()
	if strings.Contains(stdout, `"routes"`) || strings.Contains(stderr, "Route ") || strings.Contains(stderr, "routing flags") {
		t.Errorf("an uncontracted run without flags must show nothing new:\nstdout: %s\nstderr: %s", stdout, stderr)
	}
	_, stderr = run("--max-seconds", "5")
	if !strings.Contains(stderr, "routing flags have no effect") {
		t.Errorf("a limit on a workflow with no routed step must say it did nothing:\n%s", stderr)
	}
}

// The flags arrive as the engine's ObjectiveSpec, and no flag at all is nil — today's call.
func TestGH1467_ObjectiveFlagsRoundTrip(t *testing.T) {
	opts, _, err := parseRunArgs([]string{"--max-seconds", "5", "WF", "--max-cost=0.25", "--tiebreak", "quality, cost"})
	if err != nil {
		t.Fatal(err)
	}
	o := opts.objective
	if o == nil || o.MaxSeconds == nil || *o.MaxSeconds != 5 || o.MaxCostUSD == nil || *o.MaxCostUSD != 0.25 ||
		strings.Join(o.Tiebreak, ",") != "quality,cost" || opts.workflowName != "WF" {
		t.Fatalf("flags did not round-trip into the objective: %+v (workflow %q)", o, opts.workflowName)
	}
	none, _, err := parseRunArgs([]string{"WF"})
	if err != nil || none.objective != nil {
		t.Fatalf("no routing flag must leave the objective nil, got %+v (err %v)", none.objective, err)
	}
}

// Bad values are refused before anything runs — with the ENGINE's message where the engine is the
// judge (negative, unknown key, duplicate), and cli's only for what the engine never sees (not a number).
func TestGH1467_BadObjectiveFlagsAreRefused(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--max-seconds", "-1", "WF"}, "objective.max_seconds must be a number ≥ 0"},
		{[]string{"--tiebreak", "price", "WF"}, "is not one of quality|cost|speed"},
		{[]string{"--tiebreak", "cost,cost", "WF"}, `names "cost" twice`},
		{[]string{"--max-cost", "cheap", "WF"}, `--max-cost must be a number, got "cheap"`},
	} {
		_, _, err := parseRunArgs(c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want an error containing %q", c.args, err, c.want)
		}
	}
	code := Run([]string{"--max-seconds", "-1", "Anything"}, "/nonexistent.db")
	if code != ExitBadArgs {
		t.Errorf("a bad routing flag must exit %d before touching the database, got %d", ExitBadArgs, code)
	}
}

// THE SECURITY PROPERTY, exercised from cli (app b690995): a local tool that is NOT declared in the
// governing manifest's local_commands is excluded — even on PATH, even when the tiebreak would rank
// it first. Here quality would pick it (q2 over the built-in's q1); the LLM has no key; so the only
// legitimate route is the built-in, and the tool's stub must never run.
func TestGH1467_UndeclaredLocalToolIsExcluded(t *testing.T) {
	db := setupRoutedDBWith(t, routedSkill, false)
	code, out, stderr := runRouted(t, db, "--tiebreak", "quality")
	d := onlyRoute(t, out, stderr)
	if code != ExitOK || d.Chosen != altBuiltin {
		t.Fatalf("exit %d chosen %d; want 0 and the built-in (%d) — an undeclared tool must not be chosen\nstderr: %s", code, d.Chosen, altBuiltin, stderr)
	}
	tool := d.Alternatives[altTool]
	if tool.Verdict != "excluded" || !strings.Contains(tool.Reason, "not_in_local_commands") {
		t.Fatalf("the undeclared tool must be excluded with not_in_local_commands, got %+v", tool)
	}
	if strings.Contains(out.Output, "local tool") {
		t.Errorf("the undeclared tool's stub ran — its output reached the result: %q", out.Output)
	}
	if !strings.Contains(stderr, "not_in_local_commands") {
		t.Errorf("the run output must show why the tool was excluded:\n%s", stderr)
	}
}

// `contract:` IS THE SWITCH (app 123135a): a contracted skill with ONE alternative is still routed —
// selected under the objective, recorded, shown — so cli must treat it as routed too. Its decision
// is only-fit, and a limit it breaks refuses it like any other.
const singleAltSkill = `---
type: skill
title: Summarise a document
contract:
  inputs:
    document: { type: text, required: true }
  output:
    type: json
    schema:
      type: object
      required: [summary]
      properties:
        summary: { type: string }
capabilities:
  - kind: builtin
    op: local.template
    params: { template: "{\"summary\": \"built-in: {{ step.context.document }}\"}" }
    expected_output: json
    declared: { seconds: 0.1, quality: 1 }
---
Body.
`

func TestGH1467_SingleAlternativeContractedStepRoutes(t *testing.T) {
	db := setupRoutedDBWith(t, singleAltSkill, true)
	code, out, stderr := runRouted(t, db)
	d := onlyRoute(t, out, stderr)
	if code != ExitOK || d.Chosen != 0 || d.DecidedBy != "only-fit" {
		t.Fatalf("exit %d chosen %d decidedBy %q; want 0, 0, only-fit\nstderr: %s", code, d.Chosen, d.DecidedBy, stderr)
	}
	if strings.Contains(stderr, "routing flags have no effect") {
		t.Errorf("a single-alternative contracted step IS routed; the no-effect note is wrong here:\n%s", stderr)
	}
	// Migration 039: a contracted step writes a record even with ONE alternative (NULL means
	// uncontracted). `show` must read that record back like any other, in text and --json.
	text := captureStdout(t, func() { Show([]string{"run", out.ExecutionID}, db) })
	if !strings.Contains(text, "Routes") || !strings.Contains(text, "decided by only-fit") {
		t.Errorf("show run must render a single-alternative step's recorded decision:\n%s", text)
	}
	raw := captureStdout(t, func() { Show([]string{"--json", "--steps", "run", out.ExecutionID}, db) })
	var detail struct {
		Steps []struct {
			Route *exec.RouteDecision `json:"route"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &detail); err != nil || len(detail.Steps) != 1 ||
		detail.Steps[0].Route == nil || detail.Steps[0].Route.DecidedBy != "only-fit" {
		t.Errorf("show --json must carry the single-alternative record verbatim (err %v): %s", err, raw)
	}

	db2 := setupRoutedDBWith(t, singleAltSkill, true)
	code, out, stderr = runRouted(t, db2, "--max-seconds", "0.01")
	d = onlyRoute(t, out, stderr)
	if code == ExitOK || d.DecidedBy != "none-fit" {
		t.Fatalf("exit %d decidedBy %q; want non-zero and none-fit — one alternative over the limit is refused\nstderr: %s", code, d.DecidedBy, stderr)
	}
}
