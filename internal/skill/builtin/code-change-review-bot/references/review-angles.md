# Review Angles: Core Checklist

Language-agnostic, and loaded for every review: these angles apply to almost any change. Checks that matter only for some kinds of code (web requests, caches, messaging, money, time, migrations, dependencies, generated output, new public interfaces, privacy, model calls, data pipelines, UI, mobile, cross-platform, cloud cost) live in `references/axes/`; `SKILL.md` step 2 lists them and says when to load each. Pair this file with the language files for the specific forms these issues take. You don't need to tick every box on every change. Spend time where the change carries risk.

## Contents

- Tier 1: Is it right? (correctness, intent, errors, concurrency, blast radius)
- Tier 2: Is it safe to ship? (security, compatibility, operability)
- Tier 3: Is it good code? (performance, altitude, duplication, simplicity, consistency, readability)
- Tier 4: Is it verified? (tests, weakened verification, docs)

---

## Tier 1: Is it right?

### Correctness and logic
- Boundaries: empty, single element, max size, zero, negative, overflow, NaN, unicode and multi-byte strings, time zones, DST, leap days. In a function that enforces a size limit, check every return arm, including the empty, EOF or zero-length success arm.
- Off-by-one in loops, slices, ranges and pagination (inclusive versus exclusive).
- Inverted or incomplete conditionals. Check `&&`/`||` precedence and De Morgan errors.
- Null, undefined or missing values on every new path, including optional fields from external input.
- Equality semantics: reference versus value, float comparison, case sensitivity, locale.
- State machines: every transition handled, no unreachable or stuck states.
- Copy/paste slips: a variable reused from the block above when it should be the new one.
- Unit mismatches at every boundary: cents versus whole units, ms versus s versus ns, bytes versus KiB versus KB, degrees versus radians. Read the callee's definition or the config key's documentation for the unit; a bare `timeout=30` or `amount=1999` says nothing.
- Precision across boundaries: 64-bit integers (IDs, nanosecond timestamps) sent as JSON numbers to JavaScript lose precision above 2^53; a narrower column, field or type truncates.
- Integer division where a fraction was meant; percentages stored as 0–1 in one place and 0–100 in another.
- Separators inside values: where a value is written into a format that separates by newline, space, tab or NUL (a line-based batch protocol, a header, a CSV row, a log line), what if the value contains that separator, or a lone `\r`? Reading it back must give the same value, or the value must be refused or sent another way. Two readers of the same data must treat `\r\n`, a bare `\r` and a missing final newline alike.

### Intent fidelity
- Does the change do what the description says, *completely*? Look for missed call sites, a rename half done, a flag added but never read.
- Is there unrelated change mixed in? It may be accidental (debug code, commented-out blocks, changed defaults).
- Has existing behaviour been removed or changed without that being stated?
- Scope with a concrete cost: report a change that bundles parts which must deploy or roll back separately (a destructive migration with an unrelated feature, a risky behaviour change inside a large mechanical refactor that hides it from review), as a `[P4] MINOR (Quality)` finding naming that cost. Size alone, or a different way of splitting the work, is not a finding.

### Error handling and failure modes
- Swallowed errors (empty catch, ignored return codes, `_ =` discards).
- Fail-open versus fail-closed: on error, does an auth or permission check deny?
- Partial failure: if step 2 of 3 fails, is state consistent? Is there cleanup or a rollback? What did the earlier steps leave behind (a pending grant that blocks all later work)? Does the error path still do what the success path does afterwards (halt the work whose authority the half-done change already withdrew)?
- Two-phase changes (a record plus the real thing it describes: ACL, file, external API): which is written first, and what does a crash between them leave? Where the real thing enforces and the record only states intent: widen by recording, then applying; narrow by applying the revoke, then recording. Effective state must never exceed the recorded one after a crash, and recovery must be able to finish or undo the change. If anything authorizes from the record itself, make the writes atomic (transaction, compare-and-swap) or name the authoritative side and its recovery.
- Replay and recovery: code that rebuilds state from a journal, log or events must be at least as strict as the writer that produced each record (its version's rules, within the supported compatibility range). Reject transitions that writer never produces (a removal while dependents remain, a grant without the flags that justify it); legacy and hand-edited data is where this shows.
- External calls: timeouts set? Retries bounded, with backoff? Are retried operations idempotent? An "already done" check must test actual state, not compare the request with the recorded one, or a half-done state reads as complete.
- Error messages: useful to the operator, safe for the end user (no stack traces or internals), and right for every case that reaches them. Advice written for one caller ("create the file, then extend it with edits") misleads when a different tool or input lands on the same message.
- Fallbacks obey the limits they enforce: a refusal, placeholder or truncated result must itself fit the configured cap at the smallest supported setting, or the fallback fails exactly where it was meant to recover. A compact form that drops identifying fields (a call ID) loses its meaning when replayed later.
- Degraded results: when a fallback, failover or retry gives a result with weaker guarantees than the normal path (only part of what was asked, such as a listing cut short, or a model answer given without the tools it was meant to use), does the code that uses the result know? It must not act on it as it would on a full one: an absence in a truncated listing proves nothing, and an answer that never read the code is not a review of it. A fallback that is only slower, or takes another route to the same complete answer, is not degraded.
- Resource cleanup on *every* path, including error paths (files, sockets, locks, transactions).

### Concurrency and state
- Check-then-act races (exists → create, read → modify → write without a lock or CAS).
- Shared mutable state across threads, requests, goroutines or async tasks.
- Lock ordering (deadlock), locks held across I/O or awaits.
- Async ordering assumptions: un-awaited promises or tasks, fire-and-forget that loses errors.
- Caches: invalidation on write, stampede, stale reads after update, and entries that outlive the permission that allowed them (see "Revocation and derived data", under Security).
- Saved conclusions and their inputs: a result kept for later (a finding, a cache entry, an approval, a computed status) must be checked again when anything it was worked out from changes, not only its own file, key or record. A conclusion about a caller can be made wrong by a change to its callee alone.

### Blast radius
- Every caller of a changed signature, behaviour, default or return value. Find them; don't assume.
- Changed defaults: who relied on the old one?
- Shared code (utils, base classes, middleware): the change applies to every consumer, not only the one the author had in mind.
- Sibling implementations: where several implementations take the same input (provider adapters, storage backends, platform ports, parsers for two wire formats), follow the unusual input the change is about (malformed, oversized, empty, an object where a string belongs) through each one. They should reach the same outcome, or the difference should be stated. A rule added in one adapter often leaves another rejecting, or accepting, that input before the new rule runs. Guards too: when a new path creates or changes a guarded resource, list the other paths that do (add, update, remove, replay or recovery, import; CLI, UI, API) and compare checks: one the older paths make and the new one omits is a finding if it guards an invariant the new path can also violate (a uniqueness check does not apply to a removal). For overlap, containment or uniqueness between two kinds of record, check both creation orders.

## Tier 2: Is it safe to ship?

### Security
- Injection: SQL, shell, LDAP, template, header, log and path, wherever untrusted data meets an interpreter.
- AuthN/AuthZ: is the check present on *every* new endpoint or action? Object-level authorization, not only "logged in"?
- Revocation and derived data: once a permission, grant or setting is withdrawn, is anything saved or derived from it (cached tool results, saved output, summaries, replayed history) still used or sent? Check at use time, for every derivative and source type; bind to the item's identity, not its name (remove A, add B under the same name); re-check inside long loops, not only at the start.
- Trust boundaries: is client-supplied data trusted for prices, roles, IDs or redirects?
- Secrets: hard-coded keys, secrets in logs, errors or URLs, overly broad tokens. Redaction, sanitization or validation applied per chunk, slice, page or frame misses a value split across the boundary.
- Unsafe deserialization, XXE, SSRF (user-controlled URLs fetched server-side), open redirects.
- Path traversal on any file path built from input. The command-line arguments and environment of a tool that CI jobs or agents run count as input in two cases. One is when they can carry less-trusted data: a workflow input a PR controls, or a command an agent builds from PR content. The other is when the project enforces an analyser that flags them, such as SonarQube's `pythonsecurity:S8707`; the gate rule in `reporting.md` then ranks the finding. In either case, follow the answer the project already uses: resolve the path and require it to stay under a work folder, or take no path arguments at all. Otherwise, a path argument from a trusted caller is not a finding.
- Crypto: home-grown schemes, weak algorithms, non-constant-time comparison of secrets, predictable randomness.
- Output encoding: XSS where data reaches HTML or JS contexts.
- DoS vectors: unbounded input sizes, regex backtracking (ReDoS), unbounded loops or recursion on input.

### Contracts and compatibility
- Public API, CLI flags, config keys, environment variables, event and message schemas, file formats: is the change backward compatible?
- Serialized data at rest: can the new code read old data, and can old code (during a rollout or downgrade) read new data? Check the largest record the new code can write once encoded (escaping, multi-byte characters, framing), not a typical one: a raised size limit can produce records an older reader or another service rejects.
- Enum or union additions: do consumers handle unknown values?
- Semver: does the change match the version bump?
- Tool and runtime versions: a flag, option or feature of an external tool, runtime or library (a `git` or compiler flag, a standard-library function, an API field) that the oldest version the project supports lacks. Where the project checks a minimum version, the tests and every code path must respect it too: a test fixture that uses a newer flag fails, rather than skips, on a version the code itself would refuse.

### Operability
- Can it be turned off (feature flag) or rolled back cleanly?
- Observability: logs at the right level, metrics or traces on the new path, enough context to debug an incident.
- Logs don't leak PII or secrets, and aren't so noisy that they bury signal or cost money.
- Config: new settings documented, safe defaults, validated at startup.
- Deploy ordering: does this need a migration, infra change or another service deployed first?

## Tier 3: Is it good code?

### Performance and efficiency
- Algorithmic: nested loops over growing collections, repeated linear scans that should use a map or set.
- N+1 queries or calls in a loop; missing batching.
- Work in hot paths that could be hoisted, cached or done once.
- Unbounded growth: caches without eviction, lists that grow per request, unbounded queues.
- Blocking I/O on event loops or UI threads.
- Over-fetching (`SELECT *`, full objects when you need IDs), missing pagination.
- But: don't flag micro-optimizations in cold code. Only flag a real cost on a real path.

### Altitude
- Is the fix at the layer where the problem originates, or patching a symptom downstream?
- A special case added where the general mechanism should be fixed, or the general mechanism changed when a local fix would do.
- Logic placed in the wrong layer (business rules in controllers or UI, I/O in domain models).
- Workarounds for a bug in your own code that should be fixed at the source.

### Duplication and reuse
- Copy-paste within the diff.
- Reimplementation of a helper or utility that already exists in the repo or standard library (search before flagging).
- Parallel structures that will drift (two lists of the same thing that must stay in sync).

### Simplicity and over-engineering
- Abstractions with one implementation and no clear second coming.
- Configurability or extension points nobody asked for.
- Dead code, unused parameters, leftover debug code. Search the whole repository and every build target (including registration tables, routes, reflection and macros) before calling code dead; a static analyser's "unused" alert is a lead, not proof.
- The reverse: clever one-liners that should be boring and readable.

### Consistency
- Matches the codebase's established patterns for errors, logging, naming, file layout and dependency injection.
- Doesn't introduce a second way of doing something the codebase already does one way.
- Follows the rules that recent commits applied to sibling code, where their reason applies. A sibling changed "for Sonar Sxxxx" sets the rule for new code that the same analyser rule would flag. A sibling that dropped its file argument because it only ever reads one fixed file does not forbid a file argument in a tool that needs one: check the path the way the project does instead (`SKILL.md`, step 3).

### Readability
- Names say what things are. Functions do one thing at one level of abstraction.
- Comments explain *why* (constraints, non-obvious decisions), not *what*.
- Magic numbers or strings named.

## Tier 4: Is it verified?

### Tests
- Does a test exercise the new or changed behaviour? Would it *fail* if the change were reverted? Search the whole test tree (unit, integration, conformance) for the function, endpoint or scenario before reporting a test as missing.
- Edge cases from tier 1 covered, not only the happy path.
- Over-mocking: the test mocks the very thing it should be testing.
- Persistence round trips: a test of replay, restore, resume or migration must reload from storage (close and reopen, restart, a fresh reader) before it asserts. Reusing the object that did the writing passes even when nothing, or the wrong thing, was written.
- Flakiness sources: time, randomness, ordering, network, shared global state, sleeps.
- Test names describe behaviour; assertions are specific (not just "no exception").
- Bug fixes come with a regression test.

### Weakened verification
The change can make the existing safety net weaker as well as adding to it. Check every edit to tests, test config and CI in the change set, not only new tests:
- Tests deleted, skipped (`skip`, `xfail`, `@Disabled`, `t.Skip`, `it.skip`, `#[ignore]`) or commented out. Deleting a test whose subject the change also deletes is fine; deleting or skipping a test of behaviour that still exists, especially one that was failing, hides a regression.
- Assertions loosened: an exact value replaced by "not null", "contains" or a wider tolerance; an expected error removed; an `assert` turned into a log line.
- Expected values rewritten to match new output: snapshot and golden files regenerated wholesale, or expected numbers edited, in a change that does not mean to change that behaviour. Each changed expectation needs a reason the intent covers.
- Flakiness hidden rather than fixed: retries, longer sleeps or `rerun` markers added to a test that sometimes fails, without finding why.
- CI and tool config: `continue-on-error`, `|| true`, `allow_failure`, a check removed from the required list, a coverage or lint threshold lowered, a rule disabled, files added to an exclude list, a type checker relaxed (`strict` off, a new blanket `ignore`).
- Mocks widened so the test no longer touches the code under change.

### Documentation
- README, API docs, changelog and migration notes updated for user-visible changes.
- Comments and docstrings near edited lines still true.
- **Every factual claim the change adds or edits is true.** Prose in docs, ADRs, changelogs, runbooks and agent files (`AGENTS.md`, `CLAUDE.md`) states a contract: error and status codes, limits and sizes, file names and paths, config keys, defaults, preconditions, which cases succeed and which fail. An "always", "never" or "strict" claim must survive the exceptions the code deliberately makes (rounding up to a whole character). List the concrete claims in each changed paragraph and check each one against the code or decision record it describes, at the layer it describes (`verification.md`, "Doc claim checked at the wrong layer"). Treat these docs as part of the code change, not as prose to skim.
- Recovery, upgrade and migration steps: walk them against the code. Does doing exactly what the doc says reach the promised state? A step that leaves out something the code also reads (rotated archives, a cache, a second config location) leaves the operator stuck while believing they followed the fix.
- Compatibility and limit claims hold at the boundary, not only in the typical case ("an older build can open it" must survive the largest record this build writes).
- Statements that must agree do: a changelog entry with its neighbours and the version bump, a summary (`README`, `AGENTS.md`) with the detailed doc, a doc with the ADR it cites. A summary that drops a condition is the version readers act on. For a fact the change states or edits, grep its term in every doc, not only the docs in the diff, and compare each statement.
