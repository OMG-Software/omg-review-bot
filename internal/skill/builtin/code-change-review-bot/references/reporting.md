# Ranking Findings

Severity is a priority rank from `[P1]` (most severe) to `[P5]` (least severe). Rate impact times likelihood, not how interesting the finding is. Give each finding exactly one rank, in the field or form the host's output format asks for.

| Label | Meaning | Examples |
|---|---|---|
| `[P1] CRITICAL` | Will cause serious harm in normal use, or is exploitable to cause serious harm. Block the merge. An exploit with limited impact is ranked by that impact, not raised to P1 because it is exploitable. | Auth bypass, SQL injection, data loss or corruption, crash on the main path, irreversible migration bug |
| `[P2] MAJOR` | Wrong behaviour that users or operators will hit, or a serious risk under realistic conditions. Fix before merging. | Race causing duplicate charges, unhandled error on a common path, breaking API change, N+1 on a hot endpoint |
| `[P3] MINOR (Defect)` | Wrong behaviour in edge cases or uncommon conditions, with limited impact. Fix in this change; need not block the merge. | Missing timeout, edge-case off-by-one, error swallowed on a rare path |
| `[P4] MINOR (Quality)` | No wrong behaviour today, but a real maintainability or operability cost, or a clear improvement with small impact. Fix when convenient. | Missing test for new logic that works, wrong-altitude fix, misleading log message, small duplication, avoidable complexity |
| `[P5] NIT` | Style or taste; no behavioural effect. Report them when the host's severity threshold reaches `[P5]` or it sets none. | Formatting the linter missed, naming, wording |

`[P1]` and `[P2]` block the merge; `[P3]` to `[P5]` do not.

A change that fails a gate the project enforces cannot merge as it stands, so the finding is at least `[P2] MAJOR` however small the real risk. A gate counts as enforced when it is a required check, or when it is an analyser's quality gate (such as SonarQube's) that the project shows it keeps passing. The evidence is in its docs (`AGENTS.md`, `CONTRIBUTING.md` or the like say so), or in its recent history (commits that fix the analyser's alerts before merging). An advisory analyser that meets none of these is ranked by real risk like any other finding. The `[P2]` floor holds before the gate has run, when the new code plainly breaks a rule the gate enforces. Word the claim as the gate failing, not as an exploit ("`--deb` and `--output` trip `pythonsecurity:S8707`, which the SonarQube quality gate enforces"). A verifier can then refute it only by showing that the rule doesn't fire or that the gate isn't enforced. In the body, rate the real risk on its own ("the real risk is low because only the release job passes these paths"). The rule below, to pick the less severe of two labels, does not lower it: the gate, not the reviewer, decides that it blocks. A false alarm from the analyser is still `[P2]`, with the fix being to suppress it the way the project records suppressions, since it blocks until someone does.

`(Defect)` versus `(Quality)` depends on whether the code behaves wrongly, not on what kind of work the fix is. A missing test is `[P4] MINOR (Quality)` on its own; if the untested code is actually broken, report the bug at its own rank and mention the missing test in the fix.

Documentation behaves wrongly when someone acts on it. A false claim that an operator, user or integrator will follow (a recovery step that doesn't recover, a wrong error code to search for, a compatibility promise the format breaks) is a `(Defect)`, ranked by what following it causes, on the same scale as code: `[P3]` usually, `[P2]` when following it leaves them stuck in normal use, and `[P1]` when following it in normal use loses or corrupts data (a recovery step that deletes the only copy). Stale or imprecise wording that changes no one's action is `[P4] MINOR (Quality)`.

When torn between two labels, pick the less severe one (the higher number) and say in the finding what would raise it ("this would be [P2] MAJOR if the endpoint is public").

Confidence is separate from severity. A finding is **Confirmed** (traced end to end or reproduced) or **Plausible** (credible path, but the deciding fact is out of reach, such as production config, another service or a runtime condition you can't reproduce). State it only when Plausible, together with what would confirm it. If you could check that yourself (read a file, search the repository), do it before reporting: the finding is then Confirmed or dropped. A Plausible `[P1] CRITICAL` still belongs at the top. `references/verification.md` has the full rules.

A finding that hinges on something you can't see can be a question, ranked by what breaks if the answer is yes: "Can `user_id` be null when this is called from the webhook path?"
