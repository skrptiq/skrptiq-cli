package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GH#1079 (2026-12-18) — check 1 of engine-chain-check.sh, exercised BEHAVIOURALLY.
//
// The App's sender dispatches `engine-updated` only when engine/ changed since the
// previous v* tag. Check 1 used to demand a dispatch after the NEWEST release
// regardless, so v0.1.0-beta.81 — no engine change, dispatch correctly skipped —
// held the watchdog red for twelve days on a chain that was working.
//
// These tests run the real script against a fabricated App history and a fake `gh`.
// They assert exit codes, not source text: the GREEN case is the incident, and the
// RED cases are the condition the watchdog exists for. A fix that made the incident
// green by grading less would fail the red ones.
//
// Fixture history (versions sort as tags; publication times are in the past, so
// no grace period applies):
//
//	beta.1  engine/ created           (first release — owed)
//	beta.2  engine/ changed           (owed)
//	beta.3  README only, engine same  (NOT owed — the sender skips it)

type chainFixture struct {
	t       *testing.T
	root    string            // temp REPO_ROOT holding the script under test
	app     string            // fabricated App checkout
	shas    map[string]string // tag -> commit
	bin     string            // dir holding the fake gh
	relDirs []string          // one JSON file per "page" of releases
	runs    string            // JSON file of repository_dispatch runs
}

func newChainFixture(t *testing.T) *chainFixture {
	t.Helper()
	for _, tool := range []string{"bash", "git", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			// Not a skip: a skipped guard reads as a passing one.
			t.Fatalf("%s is required to exercise engine-chain-check.sh: %v", tool, err)
		}
	}
	f := &chainFixture{t: t, shas: map[string]string{}}
	base := t.TempDir()
	f.root = filepath.Join(base, "cli")
	f.app = filepath.Join(base, "app")
	f.bin = filepath.Join(base, "bin")
	for _, d := range []string{filepath.Join(f.root, "scripts"), f.app, f.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// The script under test, copied so REPO_ROOT resolves to the fixture. Check 3
	// delegates to engine-pin-build.sh, which compiles against a real engine; it is
	// stubbed to pass because check 3 is not this test's subject.
	src, err := os.ReadFile(filepath.Join(moduleRoot(t), "scripts", "engine-chain-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(f.root, "scripts", "engine-chain-check.sh"), string(src))
	writeExec(t, filepath.Join(f.root, "scripts", "engine-pin-build.sh"), "#!/usr/bin/env bash\nexit 0\n")

	// Fake gh. Real `gh --paginate --jq` applies the expression to EACH PAGE, so
	// this applies it to each release file in turn — a jq that sorts per page is
	// caught here exactly as it would misbehave live.
	writeExec(t, filepath.Join(f.bin, "gh"), `#!/usr/bin/env bash
expr=""; mode=""
while [ $# -gt 0 ]; do
  case "$1" in
    --jq) expr="$2"; shift 2 ;;
    api) mode=api; shift ;;
    run) mode=run; shift ;;
    *) shift ;;
  esac
done
case "$mode" in
  api) IFS=: read -ra pages <<< "$FAKE_RELEASES"; for p in "${pages[@]}"; do jq -r "$expr" "$p" || exit 1; done ;;
  run) jq -r "$expr" "$FAKE_RUNS" ;;
  *) exit 1 ;;
esac
`)

	g := func(args ...string) string {
		t.Helper()
		full := append([]string{"-C", f.app, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)
		out, err := exec.Command("git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(f.app, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g("init", "-q")
	for _, step := range []struct{ tag, file, body string }{
		{"v0.1.0-beta.1", "engine/a.go", "package engine // 1\n"},
		{"v0.1.0-beta.2", "engine/a.go", "package engine // 2\n"},
		{"v0.1.0-beta.3", "README.md", "not the engine\n"},
	} {
		write(step.file, step.body)
		g("add", "-A")
		g("commit", "-q", "-m", step.tag)
		g("tag", step.tag)
		f.shas[step.tag] = g("rev-parse", "HEAD")
	}
	return f
}

func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// releases sets the App's published releases, split into pages as given.
func (f *chainFixture) releases(pages ...[][2]string) {
	f.t.Helper()
	f.relDirs = nil
	for i, page := range pages {
		var rs []map[string]any
		for _, r := range page {
			rs = append(rs, map[string]any{"tag_name": r[0], "published_at": r[1], "draft": false})
		}
		f.relDirs = append(f.relDirs, f.writeJSON("releases-"+string(rune('a'+i))+".json", rs))
	}
}

// dispatches sets the createdAt times of this repo's repository_dispatch runs.
func (f *chainFixture) dispatches(times ...string) {
	f.t.Helper()
	rs := []map[string]any{}
	for _, ts := range times {
		rs = append(rs, map[string]any{"createdAt": ts})
	}
	f.runs = f.writeJSON("runs.json", rs)
}

func (f *chainFixture) writeJSON(name string, v any) string {
	f.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	p := filepath.Join(filepath.Dir(f.bin), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// run executes the script with the pin at the given tag; returns exit code and output.
func (f *chainFixture) run(pinTag string) (int, string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, ".engine-pin"), []byte(f.shas[pinTag]+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(f.root, "scripts", "engine-chain-check.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+f.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"APP_CHECKOUT="+f.app,
		"FAKE_RELEASES="+strings.Join(f.relDirs, ":"),
		"FAKE_RUNS="+f.runs,
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(f.root),
	)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		f.t.Fatalf("running engine-chain-check.sh: %v", err)
	}
	return code, string(out)
}

var fixtureReleases = [][2]string{
	{"v0.1.0-beta.1", "2026-01-01T00:00:00Z"},
	{"v0.1.0-beta.2", "2026-02-01T00:00:00Z"},
	{"v0.1.0-beta.3", "2026-03-01T00:00:00Z"},
}

// THE INCIDENT. Newest release changed nothing under engine/; the dispatch owed by
// the release before it arrived. Old behaviour: exit 1, "NO DISPATCH ARRIVED".
func TestGH1079_EngineSilentNewestReleaseOwesNoDispatch(t *testing.T) {
	f := newChainFixture(t)
	f.releases(fixtureReleases)
	f.dispatches("2026-02-01T00:05:00Z") // for beta.2
	code, out := f.run("v0.1.0-beta.2")
	if code != 0 {
		t.Fatalf("exit %d, want 0 — an engine-silent release owes no dispatch, and the one owed by beta.2 arrived:\n%s", code, out)
	}
	for _, want := range []string{"CHECK 1 ok", "since v0.1.0-beta.2", "owed no dispatch: v0.1.0-beta.3"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q — the verdict must name which release owed the dispatch and which did not:\n%s", want, out)
		}
	}
}

// THE GUARDED CONDITION. The newest release changed engine/ and no dispatch came.
func TestGH1079_EngineChangingReleaseWithoutDispatchIsRed(t *testing.T) {
	f := newChainFixture(t)
	f.releases(fixtureReleases[:2])
	f.dispatches("2026-01-01T00:05:00Z") // only for beta.1
	code, out := f.run("v0.1.0-beta.2")
	if code != 1 || !strings.Contains(out, "NO DISPATCH ARRIVED") || !strings.Contains(out, "v0.1.0-beta.2") {
		t.Fatalf("exit %d, want 1 with NO DISPATCH ARRIVED naming v0.1.0-beta.2:\n%s", code, out)
	}
}

// THE TRAP A LOOSER FIX FALLS INTO. An engine-silent release sits on top of an
// engine-changing one whose dispatch never came, and the pin was moved to beta.2 by
// hand — so check 2 is silent. Only check 1 can see this, and it must look past
// beta.3 to the release that actually owed the dispatch.
func TestGH1079_SkippedReleaseDoesNotHideAnEarlierMissingDispatch(t *testing.T) {
	f := newChainFixture(t)
	f.releases(fixtureReleases)
	f.dispatches("2026-01-01T00:05:00Z") // only for beta.1
	code, out := f.run("v0.1.0-beta.2")
	if code != 1 || !strings.Contains(out, "NO DISPATCH ARRIVED") || !strings.Contains(out, "v0.1.0-beta.2") {
		t.Fatalf("exit %d, want 1 with NO DISPATCH ARRIVED naming v0.1.0-beta.2 — an engine-silent "+
			"release on top must not excuse the missing dispatch beneath it:\n%s", code, out)
	}
	if !strings.Contains(out, "CHECK 2 ok") {
		t.Errorf("fixture no longer isolates check 1 — check 2 was expected to pass on the hand-bumped pin:\n%s", out)
	}
}

// A first release always dispatches, by the sender's rule.
func TestGH1079_FirstReleaseOwesADispatch(t *testing.T) {
	f := newChainFixture(t)
	f.releases(fixtureReleases[:1])
	f.dispatches()
	code, out := f.run("v0.1.0-beta.1")
	if code != 1 || !strings.Contains(out, "a first release always dispatches") {
		t.Fatalf("exit %d, want 1 naming the first-release rule:\n%s", code, out)
	}
}

// Pagination. gh applies --jq per page, and page order is the API's, not ours, so
// the newest release is tried on each page in turn. Both orders matter: with the
// newest on the first page, a per-page sort followed by `head -1` passes by luck
// (found by mutation — this test originally used only that order and let a
// per-page sort survive).
func TestGH1079_ReleasesAcrossPagesResolveToOneNewest(t *testing.T) {
	for name, pages := range map[string][][][2]string{
		"newest on first page": {fixtureReleases[2:], fixtureReleases[:2]},
		"newest on last page":  {fixtureReleases[:2], fixtureReleases[2:]},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChainFixture(t)
			f.releases(pages...)
			f.dispatches("2026-02-01T00:05:00Z")
			code, out := f.run("v0.1.0-beta.2")
			if code != 0 || !strings.Contains(out, "App newest release : v0.1.0-beta.3  (published") {
				t.Fatalf("exit %d, want 0 with beta.3 as the single newest release across pages:\n%s", code, out)
			}
		})
	}
}

// Fail closed: a release whose tag the checkout lacks cannot be graded.
func TestGH1079_MissingReleaseTagFailsClosed(t *testing.T) {
	f := newChainFixture(t)
	f.releases(append(fixtureReleases[:3:3], [2]string{"v0.1.0-beta.4", "2026-04-01T00:00:00Z"}))
	f.dispatches("2026-02-01T00:05:00Z")
	code, out := f.run("v0.1.0-beta.2")
	if code != 2 || !strings.Contains(out, "v0.1.0-beta.4 is not present") {
		t.Fatalf("exit %d, want 2 (fail closed) naming the missing tag:\n%s", code, out)
	}
}
