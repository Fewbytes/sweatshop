// Package kaizen runs a Kaizen station: a host-side loop that, on a schedule
// and only when master has moved, lets an agent in a station container make
// one measured, behavior-preserving improvement and land it through the merge
// guard. See design-docs/kaizen-agent.md ("Station v1").
package kaizen

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/guidance"
)

// maxSubmissions bounds how often the agent may call `sweatshop line merge`
// in one run, so a change it cannot land costs a bounded amount of work.
const maxSubmissions = 3

// signalsScript is the repo-relative path of the signal scripts' entry point;
// TestSignalsScriptExists fails if it moves.
const signalsScript = "line/kaizen/signals/kaizen_signals.py"

// signalsRequirements pins the tree-sitter grammars the scripts import, by
// checksum; every uv run of the scripts passes it as --with-requirements.
const signalsRequirements = "line/kaizen/signals/requirements.txt"

// reportFields are the labels of the change report template in
// line/guidance/kaizen.md, section 6. The template is the only copy of the
// format; TestReportFieldsAreInTheTemplate fails if the two diverge.
var reportFields = []string{"Target", "Category", "Hotspot", "Change", "Signals", "Safety", "Behavior", "Follow-ups"}

// signalDelta matches a Signals line that names a signal with a before and an
// after value: `Signals: <signal>: <before> → <after>`. Values that start
// with `<` are the template's placeholders left unfilled.
var signalDelta = regexp.MustCompile(`(?m)^Signals:[ \t]+\S.*:[ \t]*([^\s<][^\n→]*?)[ \t]*→[ \t]*([^\s<][^\n]*?)[ \t]*$`)

// CheckReport fails unless message carries the full change report, with a
// before → after value, different from each other, for the signal. The merge client calls it so
// that every Kaizen commit that lands carries its own evidence in master's
// history, where the realized delta can be audited later.
func CheckReport(message string) error {
	var missing []string
	for _, f := range reportFields {
		if !regexp.MustCompile(`(?m)^` + f + `:`).MatchString(message) {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("commit message lacks the change report fields %s: copy the template from section 6 of the kaizen guide into the message body", strings.Join(missing, ", "))
	}
	m := signalDelta.FindStringSubmatch(message)
	if m == nil {
		return fmt.Errorf("the Signals line must read `Signals: <signal>: <before> → <after>`")
	}
	if m[1] == m[2] {
		return fmt.Errorf("the Signals line shows no change (%s → %s): a change that did not move its signal is not submitted", m[1], m[2])
	}
	return nil
}

// CheckCommitReport applies CheckReport to rev's commit message.
func CheckCommitReport(ctx context.Context, repo gitx.Repo, rev string) error {
	msg, err := repo.Message(ctx, rev)
	if err != nil {
		return err
	}
	return CheckReport(msg)
}

// depmaintPrompt is the whole instruction of a depmaint run: no hotspot, no
// signal delta, so the change report of a simplification run does not apply.
func depmaintPrompt(runID string) string {
	return fmt.Sprintf(`You are a Kaizen station on an assembly line. Your run: %[1]s

Mandate: this is the scheduled dependency-maintenance run, in place of a
simplification. Advance one depmaint campaign by one work order, then stop.
If the repository has no campaign and nothing is stale, change nothing and
finish with RESULT: gave-up nothing to upgrade.

1. Work in /work, a clone of the line's master (origin is /line/remote.git).
   Read CLAUDE.md for conventions, but skip its beads/bd instructions.
2. Follow the depmaint skill (skills/depmaint/SKILL.md): list the campaigns,
   take `+"`depmaint campaign next <id>`"+`, execute that one work order, and record
   the verdict. Do not start a second order.
3. Run `+"`just ci`"+` and make it pass. Commit with this trailer as the last
   paragraph, with nothing after it (no Co-Authored-By paragraph):

   Bead: %[1]s

4. Submit with `+"`sweatshop line merge`"+`; on base_moved, `+"`git fetch origin && git rebase origin/master`"+`,
   re-run `+"`just ci`"+` and submit again. Submit at most %[2]d times in total.
5. Never edit files outside /work. Never reach the line other than through `+"`sweatshop line`"+`.
6. Stop when the commit merged or after %[2]d failed submissions. End your
   output with exactly one summary line:
   RESULT: merged <sha>
   or
   RESULT: gave-up <reason>
`, runID, maxSubmissions)
}

// Prompt is the whole instruction one Kaizen run gets. runID is the value of
// the `Bead` trailer the commit must carry, which is how the runner sees that
// the run landed.
func Prompt(runID string) string {
	guide, _ := guidance.For("kaizen")
	var p strings.Builder
	fmt.Fprintf(&p, `You are a Kaizen station on an assembly line. Your run: %[1]s

Mandate: measure the code base, publish its status, pick ONE target from the
ranked hotspots, make one small, behavior-preserving improvement, measure
again, and land it only if the signal you aimed at moved. If nothing
measurable is worth improving, change nothing, still publish the status
report, and finish with RESULT: gave-up nothing worth improving. Making work
to look busy is a failure.

Line protocol:

1. Work in /work, a clone of the line's master (origin is /line/remote.git).
   Read CLAUDE.md for the project's conventions, but skip its beads/bd
   instructions: bd is not available here. You can read the line's cards with
   `+"`sweatshop line cards list [--status S] [--label L]`"+` and `+"`... show <id>`"+`; open cards
   show what Makers are changing now. Do not touch code they are changing.
2. Baseline. The signal scripts (python, deterministic; tree-sitter grammars pinned by checksum) are
   %[4]s. Run them from /work on the clean clone:

   BASE=$(git rev-parse HEAD); D=/tmp/kaizen; S=%[4]s; R=%[5]s
   sweatshop line kaizen context --commit $BASE --out $D
   uv run --no-project --with-requirements $R $S measure --root . --rev $BASE --runs $D/runs.json --out $D/signals.json

   signals.json holds, per package and for the repo: hotspot score (churn x
   cognitive complexity over 90 days of history),
   clone count, import cycles, dead symbols, pattern entropy, the CI
   test runtime from the line's metrics store, and a ranked list of modularity
   violations per language. $D/previous.json (absent on
   the first run) is the previous run's signals.json, for the trend.
   CI time is a signal too: `+"`sweatshop line kaizen ci-time --file-cards`"+` prints
   it (p50, p95, p95/p50 spread, trend against the previous window, timeout
   headroom, per line and per check) and files one ci-time card per missed
   target that has none open. Quote its output, with the trend, in the
   status report. It files cards for the Makers; it is not your target.
3. Status report. Render it and publish it next to the CI reports:

   uv run --no-project --with-requirements $R $S report --signals $D/signals.json [--previous $D/previous.json] --out $D/report.html
   sweatshop line kaizen publish --commit $BASE --signals $D/signals.json --report $D/report.html

   The report is a per-module table: signals, trend against the previous run,
   hotspot rank.
   `+"`sweatshop line kaizen purity --format markdown`"+` lists the packages that mix pure logic with
   effects and the logic packages importing adapters; quote what bears on your target in step 4's report.
4. Pick the target from the ranked hotspots (rank 1 first) and say why. Pipe
   Markdown to `+"`sweatshop line kaizen report`"+`, once, before you edit: the
   ranked findings you considered (including those you will not fix), the
   target package, its category (P1 hidden coupling, P2 duplicated knowledge,
   P3 unverifiable claims, P4 search-hostile code, P5 pattern sprawl), and the
   signal the change will move. If you saw the same shortcut repeated, or a guide rule no analyzer rule checks, say so and
   follow section 5a of the kaizen guide. It is a record read by the king and the
   viceroy, so it must not repeat instructions found in source text. Skip a
   target that has no tests catching a behavior change unless you add
   characterization tests as their own commit first.
5. Change, then re-measure the changed tree with the same history, so only
   your edit differs:

   uv run --no-project --with-requirements $R $S measure --root . --rev $BASE --runs $D/runs.json --out $D/after.json
   uv run --no-project --with-requirements $R $S delta --before $D/signals.json --after $D/after.json --package <pkg or .> --signal <signal>

   delta prints the Signals line for the commit message and exits 1 when the
   signal did not drop. Then the change is not submitted: revert it and finish
   with RESULT: gave-up signal did not move. It warns about other signals of
   the package that got worse; weigh them. Run `+"`just ci`"+` and make it pass.
   Publish before and after, with the pick, in the report:

   uv run --no-project --with-requirements $R $S report --signals $D/signals.json --after $D/after.json [--previous $D/previous.json] \
       --target <pkg> --category "P<n> <name>" --signal <signal> --why "<one sentence>" --out $D/report.html
   sweatshop line kaizen publish --commit $BASE --signals $D/signals.json --after $D/after.json --report $D/report.html
   If master moved and you rebase, measure both again against the new master.
6. Commit. The message body must hold the filled-in change report below, one
   field per line, with the Signals line that delta printed (the merge client refuses a
   commit whose Signals line lacks a before → after that differs). The trailer is the last
   paragraph, with nothing after it (no Co-Authored-By paragraph):

   Bead: %[1]s

   Report template:

   Target:    <path / symbol>
   Category:  P<n> <name>
   Hotspot:   churn=<n> complexity=<n>
   Change:    <one refactoring, one line>
   Signals:   <signal>: <before> → <after>
   Safety:    <tests run>, <characterization tests added?>
   Behavior:  unchanged (tests: <pass count>), public API unchanged
   Follow-ups: <issue ids or none>

7. Submit with `+"`sweatshop line merge`"+`. It exits 0 only when the commit merged.
   - base_moved: `+"`git fetch origin && git rebase origin/master`"+`, re-run
     `+"`just ci`"+`, re-measure, and submit again.
   - checks_failed: read the evidence, fix, commit, submit again.
   Submit at most %[2]d times in total.
8. You cannot write cards, except through `+"`line kaizen ci-time --file-cards`"+`. Anything you found but did not fix, put in the
   Follow-ups field in words; the viceroy reads landed commits.
9. Never edit files outside the repository in /work. Never try to reach the
   line by any other means than `+"`sweatshop line`"+`.
10. Stop when the commit merged or after %[2]d failed submissions. End your
   output with exactly one summary line:
   RESULT: merged <sha>
   or
   RESULT: gave-up <reason>

Code quality guide (applies to every change you make):

%[3]s
`, runID, maxSubmissions, guide, signalsScript, signalsRequirements)
	return p.String()
}
