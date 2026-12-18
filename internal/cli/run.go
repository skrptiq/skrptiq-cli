package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	exec "github.com/skrptiq/engine/execution"
	eng "github.com/skrptiq/skrptiq-cli/internal/engine"
	"github.com/skrptiq/skrptiq-cli/internal/toolobject"
)

// runUsage is the one usage line every `run` argument failure prints, so a bad
// invocation always says the same thing.
const runUsage = "Usage: skrptiq run [--input key=value] [--output path] [--json] [--yes|--strict] [--gate-timeout N] [--non-interactive] [--max-seconds N] [--max-cost N] [--tiebreak quality,cost,speed] <workflow>"

// inputFlag collects multiple --input k=v flags.
type inputFlag []string

func (f *inputFlag) String() string { return strings.Join(*f, ", ") }
func (f *inputFlag) Set(val string) error {
	*f = append(*f, val)
	return nil
}

// Run handles `skrptiq run <workflow> [--input k=v] [--output path] [--json] [--yes|--strict] [--gate-timeout N]`.
func Run(args []string, dbPath string) int {
	// GH#992 — parseRunArgs honors flags in any position and rejects an
	// unknown flag outright, rather than letting Go's flag package stop at the
	// workflow name and discard everything after it.
	opts, fs, err := parseRunArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, runUsage)
			fs.SetOutput(os.Stderr)
			fs.PrintDefaults()
			return ExitBadArgs
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		fmt.Fprintln(os.Stderr, runUsage)
		return ExitBadArgs
	}

	if opts.workflowName == "" {
		fmt.Fprintln(os.Stderr, runUsage)
		return ExitBadArgs
	}
	workflowName := opts.workflowName

	// Parse inputs.
	inputMap, err := parseInputs(opts.inputs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return ExitBadArgs
	}

	engine := OpenEngine(dbPath)
	if engine == nil {
		return ExitFailed
	}
	defer engine.Close()

	// Find workflow.
	node, err := engine.FindNodeByTitle(workflowName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return ExitFailed
	}
	if node == nil || node.Type != "workflow" {
		fmt.Fprintf(os.Stderr, "Workflow not found: %s\n", workflowName)
		return ExitBadArgs
	}

	// Build plan to check for required inputs.
	plan, err := engine.BuildPlan(node.ID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Plan error: %v\n", err)
		return ExitFailed
	}

	// Check all required inputs are provided. GH#975 — the gate reads the
	// author's declaration from plan.InputMeta, not just the flat
	// plan.InputVariables list. Both have always been on the plan; consulting
	// only the flat list is what made `skrptiq run weekly-report` refuse an
	// input its own prompt frontmatter declares `required: false`.
	for _, varName := range plan.InputVariables {
		if _, ok := inputMap[varName]; ok {
			continue
		}
		if inputIsDeclaredOptional(plan, varName) {
			continue
		}
		fmt.Fprintf(os.Stderr, "Missing required input: %s\n", varName)
		fmt.Fprintf(os.Stderr, "  Use: --input %s=<value>\n", varName)
		return ExitBadArgs
	}

	// Execute.
	fmt.Fprintf(os.Stderr, "Running: %s\n", plan.WorkflowTitle)
	ctx := context.Background()
	var lastOutput string
	var executionID string
	gateMode := gateDefault
	if opts.autoYes {
		gateMode = gateAutoApprove
	}
	if opts.strict {
		gateMode = gateStrict
	}

	// GH#873 — map builtin steps by position so the live timeline renders them as
	// distinct, read-only objects rather than plain node rows.
	builtins := toolobject.NewRegistry().ByPosition(plan)

	// GH#1467 — routing. A limit on a workflow with no routed step changes nothing, and accepting it
	// in silence would read as if it had applied; say so, then run as asked.
	var routes []stepRoute
	routing := routeOpts{objective: opts.objective, routed: eng.PlanRoutes(plan), routes: &routes}
	if opts.objective != nil && !routing.routed {
		fmt.Fprintf(os.Stderr, "Note: the routing flags have no effect — no step in %s is a contracted skill with alternatives.\n", plan.WorkflowTitle)
	}

	result := runWorkflow(ctx, engine, node.ID, inputMap, gateMode, opts.gateTimeout, opts.nonInteractive, &lastOutput, &executionID, builtins, routing)

	// Output.
	if opts.jsonOut {
		out := map[string]any{
			"workflow":    plan.WorkflowTitle,
			"executionId": executionID,
			"status":      result.status,
			"output":      lastOutput,
			"error":       result.err,
		}
		// Only when something routed, so an uncontracted run's JSON is unchanged.
		if len(routes) > 0 {
			out["routes"] = routes
		}
		outputJSON(os.Stdout, out)
	} else if opts.outputPath != "" {
		if err := os.WriteFile(opts.outputPath, []byte(lastOutput), 0644); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing output: %v\n", err)
			return ExitFailed
		}
		fmt.Fprintf(os.Stderr, "Output written to %s\n", opts.outputPath)
	} else if lastOutput != "" {
		fmt.Print(lastOutput)
		if !strings.HasSuffix(lastOutput, "\n") {
			fmt.Println()
		}
	}

	return result.exitCode
}

type gateHandling int

const (
	gateDefault gateHandling = iota
	gateAutoApprove
	gateStrict
)

type runResult struct {
	status   string
	err      string
	exitCode int
}

// gateDecision is handleGate's verdict on a pause. handleGate renders the gate
// and reads the decision; it does NOT call the engine. GH#968 — resuming from
// inside the runner's progress callback is the bug: the callback fires before
// the runner writes status='paused', and ResumeExecution refuses anything that
// is not already paused ("execution is not paused (status: running)").
type gateDecision struct {
	approved bool
	input    string
	// reason is the stderr line explaining a decline; empty when approved.
	reason string
	// timedOut distinguishes "the human never answered" from "the human said no",
	// so automation can match the two apart (ExitTimeout vs ExitFailed).
	timedOut bool
}

// routeOpts carries GH#1467's routing into runWorkflow: the run-scope objective, whether the plan
// has any routed step (when false, no route is looked up at all — an uncontracted run does exactly
// what it did before), and where the decisions are collected for `--json`.
type routeOpts struct {
	objective *exec.ObjectiveSpec
	routed    bool
	routes    *[]stepRoute
}

func runWorkflow(ctx context.Context, engine *eng.App, nodeID string, inputs map[string]string, gate gateHandling, gateTimeoutSec int, nonInteractive bool, lastOutput *string, execID *string, builtins map[int]toolobject.ToolObject, routing routeOpts) runResult {
	var finalErr string
	// refusedHeadline is set when a route was refused: the final failure line prints it instead of
	// the full refusal, whose alternatives the route table has already shown.
	var refusedHeadline string

	// lookupRoute fetches the decision the engine recorded for a step that has just finished or
	// failed, and keeps it for --json. A lookup that fails is KEPT as unreadable, never dropped:
	// silence would read as "this step did not route". nil means the step did not route.
	lookupRoute := func(evt exec.ProgressEvent, label string) *stepRoute {
		if !routing.routed || evt.StepID == "" || *execID == "" {
			return nil
		}
		d, unreadable, err := engine.StepRoute(*execID, evt.StepID)
		if err != nil {
			unreadable = "could not read the route decision: " + err.Error()
		}
		if d == nil && unreadable == "" {
			return nil
		}
		sr := stepRoute{Position: evt.Position, Step: label, Route: d, Unreadable: unreadable}
		if routing.routes != nil {
			*routing.routes = append(*routing.routes, sr)
		}
		return &sr
	}
	printRoute := func(sr *stepRoute) {
		switch {
		case sr == nil:
		case sr.Route != nil:
			renderRoute(os.Stderr, "    ", sr.Step, sr.Route)
		default:
			renderRouteUnreadable(os.Stderr, "    ", sr.Step, sr.Unreadable)
		}
	}

	// pendingGate holds the gate event the engine paused on, for the resume loop
	// below to act on once the engine call has returned.
	var pendingGate *exec.ProgressEvent

	// titleByPos remembers the title the planner gave each position, and
	// gatePositions which of them are gates. Resume's events for the approved
	// gate step carry no title (and its decline event carries the node ID), so
	// without this the resumed leg renders a blank or an opaque label.
	titleByPos := make(map[int]string)
	gatePositions := make(map[int]bool)

	// stepLabel is the builtin object's label for a builtin step, else the node
	// title — falling back to the remembered title only when the event has none,
	// so a parallel group's siblings can never borrow each other's label.
	stepLabel := func(evt exec.ProgressEvent) string {
		if obj, ok := builtins[evt.Position]; ok {
			return obj.Label()
		}
		if evt.NodeTitle != "" {
			return evt.NodeTitle
		}
		if t, ok := titleByPos[evt.Position]; ok {
			return t
		}
		return fmt.Sprintf("step %d", evt.Position)
	}

	// chunked collects the streaming output of the step currently running, so a
	// non-streaming step's output can be taken from step-completed WITHOUT
	// double-counting a streaming step that already delivered the same text as
	// chunks. Deterministic steps (local.*, cache hits) emit no chunks at all —
	// their output arrives only on step-completed, and ignoring it is why a
	// template-tailed workflow printed nothing.
	var chunked strings.Builder

	// onProgress is the ONE renderer, shared by the run and every resume below.
	// Threading the same handler is what makes post-gate silence structurally
	// impossible rather than fixed-for-now: there is no second callback to leave
	// empty. Do not inline a closure at a resume call site.
	onProgress := func(evt exec.ProgressEvent) {
		switch evt.Type {
		case "execution-started":
			*execID = evt.ExecutionID
		case "step-started":
			chunked.Reset()
			if evt.NodeTitle != "" {
				titleByPos[evt.Position] = evt.NodeTitle
			}
			fmt.Fprintf(os.Stderr, "  ◌ %s\n", stepLabel(evt))
		case "step-chunk":
			fmt.Fprint(os.Stderr, evt.Chunk)
			chunked.WriteString(evt.Chunk)
			*lastOutput += evt.Chunk
		case "step-completed":
			// A gate step's output is the merged pre-gate context plus the
			// approval text — progress, not product. Render it, never pipe it.
			if chunked.Len() == 0 && !gatePositions[evt.Position] {
				*lastOutput += evt.Output
			}
			chunked.Reset()
			line := fmt.Sprintf("  ✓ %s", stepLabel(evt))
			// Builtins carry their offline/0-token treatment in the label; only
			// authorable-node steps show provider + token counts.
			if _, isBuiltin := builtins[evt.Position]; !isBuiltin {
				if evt.Provider != "" {
					line += " (" + evt.Provider + ")"
				}
				if evt.TokenUsage != nil {
					line += fmt.Sprintf(" %d tokens", evt.TokenUsage.Total)
				}
			}
			fmt.Fprintln(os.Stderr, line)
			printRoute(lookupRoute(evt, stepLabel(evt)))
		case "step-failed":
			chunked.Reset()
			finalErr = evt.Error
			sr := lookupRoute(evt, stepLabel(evt))
			msg := evt.Error
			// A refused route's error already lists every alternative, and the table below states the
			// same facts from the decision record — so above it, print only the error's headline.
			// finalErr keeps the full text for --json.
			if sr != nil && sr.Route != nil && sr.Route.Chosen < 0 {
				msg, _, _ = strings.Cut(msg, "\n")
				refusedHeadline = msg
			}
			fmt.Fprintf(os.Stderr, "  ✗ %s: %s\n", stepLabel(evt), msg)
			printRoute(sr)
		case "step-rejected":
			chunked.Reset()
			// RejectGate sets NodeTitle to the node ID; prefer the planner's title.
			label := stepLabel(evt)
			if t, ok := titleByPos[evt.Position]; ok {
				label = t
			}
			fmt.Fprintf(os.Stderr, "  ⊘ %s — declined\n", label)
		case "step-awaiting-input":
			if evt.NodeTitle != "" {
				titleByPos[evt.Position] = evt.NodeTitle
			}
			gatePositions[evt.Position] = true
			// Record only — the resume runs after the engine call returns.
			paused := evt
			pendingGate = &paused
		case "execution-completed", "execution-failed", "execution-paused",
			"execution-cancelled", "execution-resumed":
			// KNOWN AND DELIBERATELY NOT RENDERED HERE (GH#1370). All five reach
			// this callback — `execution/runner.go` and `execution/resume.go` emit
			// them through the same `onProgress` — and this renderer reports the
			// run's outcome from the returned result instead, so rendering them
			// again would double every terminal line.
			//
			// THEY ARE EXPLICIT CASES RATHER THAN LEFT TO THE DEFAULT, because the
			// default now SAYS SOMETHING: letting a known lifecycle event fall
			// through would print "this build does not know how to render it" on
			// every successful run. That is the noise the control forbids, and it
			// is how a default gets deleted.
		default:
			// GH#1370 — an event type this build cannot render. Say so rather than
			// drop it, exactly as the destination handler does for a pending type it
			// does not know: a dropped progress event is invisible, so the engine
			// gaining a type would make this renderer silently behind it.
			//
			// NOT a refusal: no verdict depends on this, and a run must not fail
			// because the renderer is behind the engine.
			fmt.Fprintf(os.Stderr, "  %s\n", eng.UnknownProgressEventLine(evt.Type))
		}
	}

	// GH#1221 — declare what this caller can do. Interactive and the handler are
	// one decision: see internal/cli/destinations.go for why setting the first
	// without the second would turn a working clipboard refusal into silence.
	interactive := interactiveRun(nonInteractive)
	cfg := eng.RunConfig{Interactive: interactive, Objective: routing.objective}
	if interactive {
		cfg.OnDestinations = cliDestinationHandler(engine.DB)
	}

	_, err := engine.RunWorkflow(ctx, nodeID, inputs, onProgress, cfg)
	if err != nil {
		if finalErr == "" {
			finalErr = err.Error()
		}
		fmt.Fprintf(os.Stderr, "Execution failed: %s\n", err.Error())
		return runResult{status: "failed", err: finalErr, exitCode: ExitFailed}
	}

	// Gate loop. A workflow can pause more than once, and a resume can itself
	// come back awaiting input — a single-gate fix would still be broken.
	var declined *gateDecision
	for pendingGate != nil {
		evt := *pendingGate
		pendingGate = nil

		decision := handleGate(evt, gate, gateTimeoutSec)
		if !decision.approved {
			if decision.reason != "" {
				fmt.Fprintln(os.Stderr, "    "+decision.reason)
			}
			// RejectGate is the real decline: it marks the gate step 'skipped' and
			// ends the execution 'cancelled'. StopExecution (the old call) only
			// cancels a REGISTERED RUNNING context — on a paused execution it did
			// nothing at all, leaving the row 'paused' forever.
			if rerr := engine.RejectGate(*execID, onProgress); rerr != nil {
				fmt.Fprintf(os.Stderr, "Gate decline failed: %s\n", rerr.Error())
				return runResult{status: "failed", err: rerr.Error(), exitCode: ExitFailed}
			}
			declined = &decision
			break
		}

		if _, rerr := engine.ResumeExecutionWithObjective(ctx, *execID, decision.input, onProgress, routing.objective); rerr != nil {
			// Never swallow this. Discarding the resume error is what hid GH#968.
			fmt.Fprintf(os.Stderr, "Resume failed after gate %q: %s\n", evt.NodeTitle, rerr.Error())
			if finalErr == "" {
				finalErr = rerr.Error()
			}
			return runResult{status: "failed", err: finalErr, exitCode: ExitFailed}
		}
	}

	return finalRunStatusShown(engine, *execID, finalErr, refusedHeadline, declined)
}

// finalRunStatus derives the reported status and exit code from the PERSISTED
// execution row. GH#968 — the runner returns a nil error on a gate pause, so
// `err == nil` never meant "completed": a run that paused and never resumed
// reported completed/exit 0 with empty output, which a caller cannot tell from a
// run that genuinely produced nothing. The database is the only honest source.
func finalRunStatus(engine *eng.App, execID, finalErr string, declined *gateDecision) runResult {
	return finalRunStatusShown(engine, execID, finalErr, "", declined)
}

// finalRunStatusShown is finalRunStatus with the line PRINTED for a failure overridden by shown when
// it is non-empty (GH#1467: a refused route prints its headline, because the route table above
// already lists every alternative). The REPORTED error stays finalErr, in full.
func finalRunStatusShown(engine *eng.App, execID, finalErr, shown string, declined *gateDecision) runResult {
	if execID == "" {
		fmt.Fprintln(os.Stderr, "Execution status unknown: no execution was started.")
		return runResult{status: "failed", err: "no execution started", exitCode: ExitFailed}
	}

	status, errMsg, err := engine.ExecutionStatus(execID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not read execution status: %s\n", err.Error())
		return runResult{status: "failed", err: err.Error(), exitCode: ExitFailed}
	}
	if errMsg != "" && finalErr == "" {
		finalErr = errMsg
	}

	switch status {
	case "completed":
		return runResult{status: "completed", exitCode: ExitOK}
	case "failed":
		if finalErr == "" {
			finalErr = "execution failed"
		}
		if shown == "" {
			shown = finalErr
		}
		fmt.Fprintf(os.Stderr, "Execution failed: %s\n", shown)
		return runResult{status: "failed", err: finalErr, exitCode: ExitFailed}
	case "cancelled":
		// A declined gate is a deliberate stop, not a crash — but it must not
		// exit 0: nothing after the gate ran.
		code := ExitFailed
		msg := "Run stopped: gate declined — no step after the gate ran."
		if declined != nil && declined.timedOut {
			code = ExitTimeout
			msg = "Run stopped: gate timed out with no answer — no step after the gate ran."
		}
		fmt.Fprintln(os.Stderr, msg)
		return runResult{status: "cancelled", err: finalErr, exitCode: code}
	case "paused":
		fmt.Fprintln(os.Stderr, "Run is still awaiting gate input — no step after the gate ran.")
		return runResult{status: "paused", err: finalErr, exitCode: ExitFailed}
	default:
		fmt.Fprintf(os.Stderr, "Run ended in unexpected state %q — no completion was recorded.\n", status)
		return runResult{status: status, err: finalErr, exitCode: ExitFailed}
	}
}

// handleGate renders a gate and returns the decision. It performs NO engine
// calls — see gateDecision.
func handleGate(evt exec.ProgressEvent, mode gateHandling, timeoutSec int) gateDecision {
	switch mode {
	case gateAutoApprove:
		fmt.Fprintf(os.Stderr, "  ⏸ Gate: %s — auto-approved (--yes)\n", evt.NodeTitle)
		return gateDecision{approved: true, input: "approved"}
	case gateStrict:
		fmt.Fprintf(os.Stderr, "  ⏸ Gate: %s — rejected (--strict)\n", evt.NodeTitle)
		return gateDecision{approved: false}
	default:
		fmt.Fprintf(os.Stderr, "  ⏸ Gate: %s\n", evt.NodeTitle)
		if evt.GateInstructions != "" {
			fmt.Fprintln(os.Stderr, "    "+evt.GateInstructions)
		}
		fmt.Fprint(os.Stderr, "    Approve? [y/N] ")

		response, timedOut := readGateInput(timeoutSec)
		if !timedOut && strings.HasPrefix(strings.ToLower(strings.TrimSpace(response)), "y") {
			return gateDecision{approved: true, input: "approved"}
		}
		if timedOut {
			return gateDecision{approved: false, reason: "Gate timed out.", timedOut: true}
		}
		return gateDecision{approved: false, reason: "Gate rejected."}
	}
}

// readGateInput reads the approval answer, reporting whether the wait timed out
// (an unanswered gate is not the same decision as a typed "no").
func readGateInput(timeoutSec int) (string, bool) {
	if timeoutSec <= 0 {
		scanner := bufio.NewScanner(os.Stdin)
		if scanner.Scan() {
			return scanner.Text(), false
		}
		return "", false
	}

	ch := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		if scanner.Scan() {
			ch <- scanner.Text()
		} else {
			ch <- ""
		}
	}()

	select {
	case response := <-ch:
		return response, false
	case <-time.After(time.Duration(timeoutSec) * time.Second):
		fmt.Fprintln(os.Stderr)
		return "", true
	}
}

// parseInputs converts --input k=v flags into a map. Handles stdin via value=-.
func parseInputs(flags []string) (map[string]string, error) {
	result := make(map[string]string)
	stdinUsed := false

	for _, f := range flags {
		idx := strings.Index(f, "=")
		if idx < 0 {
			return nil, fmt.Errorf("invalid input format: %q (expected key=value)", f)
		}
		key := f[:idx]
		value := f[idx+1:]

		if value == "-" {
			if stdinUsed {
				return nil, fmt.Errorf("stdin (-) can only be used for one input")
			}
			stdinUsed = true
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				return nil, fmt.Errorf("error reading stdin: %w", err)
			}
			value = string(data)
		}

		result[key] = value
	}

	return result, nil
}

// inputIsDeclaredOptional reports whether the author positively declared this
// `{{input.X}}` optional, via `inputs: X: required: false` in the frontmatter of
// the workflow or of a node it executes. The planner carries that declaration
// through as a three-state `*bool` (`collectInputMeta`), deliberately leaving it
// nil when the author declared nothing so each consumer applies its own rule.
//
// This is the CLI's rule, and it is the conservative half of the three-state:
//
//	required: false  → optional. Do not gate; supply nothing.
//	required: true   → gate at preflight, before a token is spent.
//	absent           → gate. NOT treated as optional.
//
// The last line is the one worth defending, because GH#975's earlier analysis
// proposed the opposite (absent ⇒ optional, so existing content cannot become
// un-runnable). Two reasons it is wrong here:
//
//  1. Inferring optionality from the ABSENCE of a marker is the same inference
//     SKRPT-STRUCTURE-PRINCIPLES Anti-Pattern 5 forbids — "genuinely-optional
//     values may default, but must be declared as optional". Optionality is a
//     positive declaration; silence is not a declaration.
//  2. The content it would affect is the content that most needs the gate. The
//     published packages with no `inputs:` block at all are single-input
//     utilities — `ioc-defanger` ({{input.text}}), `csv-to-narrative-report`
//     ({{input.csv}}), `big-log-extractor-summariser` ({{input.log}}) — where
//     the undeclared input IS the payload. Treating those as optional would run
//     a defanger over an empty string and report success.
//
// Nothing is lost by gating: the author's fix is one line of frontmatter, and
// the scan rules in this same change refuse that shape before it ships.
func inputIsDeclaredOptional(plan *exec.ExecutionPlan, name string) bool {
	meta, ok := plan.InputMeta[name]
	if !ok || meta.Required == nil {
		return false
	}
	return !*meta.Required
}
