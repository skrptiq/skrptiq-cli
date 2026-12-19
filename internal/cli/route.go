package cli

import (
	"fmt"
	"io"
	"strings"

	exec "github.com/skrptiq/engine/execution"
)

// GH#1467 — the route decision of a CONTRACTED step, rendered for a person.
//
// One renderer for `run` (live, as each routed step finishes) and `show run` (from the persisted
// record), so the two cannot describe the same decision differently. It renders the engine's own
// RouteDecision and derives nothing: the chosen alternative, every alternative's declared values
// and verdict, the objective with the scope that supplied each field, and what decided it. When
// nothing fits, the same table IS the tradeoff table — every alternative and the limit it broke.
//
//	Route  Summarise a document → built-in local.template
//	       decided by tiebreak:speed   (no limits · tiebreak speed from run)
//	       ✓ built-in local.template   0.1s  —      q1  chosen
//	         local tool `summarise`    1s    $0     q2  eligible, ranked lower by speed
//	         LLM (summarise-v2)        12s   $0.01  q4  eligible, ranked lower by speed

// stepRoute is one routed step's decision, as `run --json` reports it.
type stepRoute struct {
	Position int                 `json:"position"`
	Step     string              `json:"step"`
	Route    *exec.RouteDecision `json:"route,omitempty"`
	// Unreadable is set instead of Route when a decision was recorded but does not decode.
	Unreadable string `json:"routeUnreadable,omitempty"`
}

// renderRoute writes one routed step's decision, each line prefixed by indent.
func renderRoute(w io.Writer, indent, stepTitle string, d *exec.RouteDecision) {
	head := "refused — no alternative fits"
	if d.Chosen >= 0 && d.Chosen < len(d.Alternatives) {
		head = d.Alternatives[d.Chosen].Label
	}
	fmt.Fprintf(w, "%sRoute  %s → %s\n", indent, stepTitle, head)
	fmt.Fprintf(w, "%s       decided by %s   (%s)\n", indent, d.DecidedBy, describeObjective(d.Objective))

	labelW := 0
	for _, a := range d.Alternatives {
		if len(a.Label) > labelW {
			labelW = len(a.Label)
		}
	}
	for _, a := range d.Alternatives {
		mark := " "
		if a.Verdict == "chosen" {
			mark = "✓"
		}
		secs, cost, qual := declaredCells(a)
		note := a.Verdict
		if a.Reason != "" {
			note = a.Reason
		}
		fmt.Fprintf(w, "%s       %s %-*s  %-5s  %-6s  %-3s  %s\n", indent, mark, labelW, a.Label, secs, cost, qual, note)
	}
}

// renderRouteUnreadable says plainly that a decision exists and could not be read — never silence,
// which would read as "this step did not route".
func renderRouteUnreadable(w io.Writer, indent, stepTitle, why string) {
	fmt.Fprintf(w, "%sRoute  %s → unknown: %s\n", indent, stepTitle, why)
}

// declaredCells formats an alternative's declared seconds, cost and quality; "—" is undeclared,
// which is a different fact from zero (an undeclared value under an active limit is excluded).
func declaredCells(a exec.AltVerdict) (string, string, string) {
	secs, cost, qual := "—", "—", "—"
	if dv := a.Declared; dv != nil {
		if dv.Seconds != nil {
			secs = fmt.Sprintf("%gs", *dv.Seconds)
		}
		if dv.CostUSD != nil {
			cost = fmt.Sprintf("$%g", *dv.CostUSD)
		}
		if dv.Quality != nil {
			qual = fmt.Sprintf("q%d", *dv.Quality)
		}
	}
	return secs, cost, qual
}

// describeObjective names each active limit and the tiebreak with the scope that supplied it.
func describeObjective(o exec.EffectiveObjective) string {
	var limits []string
	if o.MaxSeconds != nil {
		limits = append(limits, fmt.Sprintf("max %gs from %s", *o.MaxSeconds, o.Scopes["maxSeconds"]))
	}
	if o.MaxCostUSD != nil {
		limits = append(limits, fmt.Sprintf("max $%g from %s", *o.MaxCostUSD, o.Scopes["maxCostUsd"]))
	}
	l := "no limits"
	if len(limits) > 0 {
		l = strings.Join(limits, ", ")
	}
	t := "tiebreak: declaration order"
	if len(o.Tiebreak) > 0 {
		t = fmt.Sprintf("tiebreak %s from %s", strings.Join(o.Tiebreak, ","), o.Scopes["tiebreak"])
	}
	return l + " · " + t
}
