# Review Angles: Core Checklist

Language-agnostic, and loaded for every review: these angles apply to almost any change. Checks that matter only for some kinds of code (web requests, caches, messaging, money, time, migrations, dependencies, generated output, new public interfaces, privacy, model calls, data pipelines, UI, mobile, cross-platform, cloud cost) live in `references/axes/`; `SKILL.md` step 2 lists them and says when to load each. Pair this file with the language files for the specific forms these issues take. You don't need to tick every box on every change. Spend time where the change carries risk.

## Contents

- Tier 1: Is it right? (correctness, intent and completeness, errors and failure isolation, resource lifecycle, concurrency, data integrity, blast radius)
- Tier 2: Is it safe to ship? (security, dependencies, compliance, compatibility, portability, operability, observability, reversibility)
- Tier 3: Is it the right change, made the right way? (necessity and scope, performance and scalability, architecture, design, duplication, simplicity, consistency, maintainability, long-term consequences)
- Tier 4: Is it verified? (testability, tests, evidence, weakened verification, new checks and gates, docs)
- How far to investigate (depth, breadth, time, conditions)

## Evaluation axes

Each evaluation axis is a different way a change can succeed or fail. Cover every one in every review. Where a change gives an axis nothing to check (a docs-only change has no concurrency), say so in the coverage note rather than skipping it silently. These axes are not the review-axis files under `axes/`, which add checks for particular kinds of code. Several rows below point at one of those files, loaded when the change has that kind of code.

| Evaluation axis | Question | Where |
|---|---|---|
| Necessity | Should this change exist at all? | Tier 3, Necessity and scope |
| Correctness | Does it produce the intended behaviour? | Tier 1, Correctness and logic |
| Completeness | Does it fully solve the problem? | Tier 1, Intent fidelity and completeness |
| Architecture | Does it belong in the right component or layer? | Tier 3, Architecture and altitude |
| Abstraction | Does it land at the right altitude? | Tier 3, Architecture and altitude |
| Design | Is the chosen approach appropriate? | Tier 3, Simplicity and over-engineering; Duplication and reuse; Long-term consequences |
| Security | Does it introduce vulnerabilities or weaken security guarantees? | Tier 2, Security; axes/access.md; axes/cryptography.md; axes/files-and-processes.md; axes/outbound-requests.md; axes/parsing.md; axes/tenancy.md |
| Privacy | Does it appropriately protect personal and sensitive data? | axes/privacy.md; Tier 2, Observability |
| Performance | Does it use computational resources efficiently? | Tier 3, Performance and scalability |
| Scalability | Does it remain effective under increasing demand? | Tier 3, Performance and scalability |
| Reliability | Does it behave predictably under expected conditions? | Tier 1, Error handling and failure modes |
| Resilience | Does it withstand and recover from failures? | Tier 1, Error handling and failure modes; axes/load-and-shutdown.md; axes/outbound-requests.md |
| Concurrency | Is it correct under concurrent execution? | Tier 1, Concurrency and state |
| Data integrity | Does it preserve data correctness and consistency? | Tier 1, Data integrity; axes/data-migrations.md; axes/tenancy.md |
| Compatibility | Does it preserve existing contracts and expectations? | Tier 2, Contracts and compatibility |
| Maintainability | Can it be understood, modified and supported? | Tier 3, Readability and maintainability |
| Complexity | Is its complexity justified by the problem? | Tier 3, Simplicity and over-engineering |
| Consistency | Does it conform to established patterns and conventions? | Tier 3, Consistency |
| Testability | Can its behaviour be independently verified? | Tier 4, Testability |
| Test coverage | Is there sufficient evidence of correctness? | Tier 4, Tests; Evidence for claims; Weakened verification; New checks and gates |
| Observability | Can its behaviour and failures be understood at runtime? | Tier 2, Observability |
| Operability | Can it be deployed, configured and supported safely? | Tier 2, Operability; axes/config-and-flags.md |
| Portability | Does it work across supported environments? | Tier 2, Portability; axes/cross-platform.md |
| Dependency management | Are introduced dependencies necessary and trustworthy? | Tier 2, Dependency management; axes/dependencies.md |
| Resource lifecycle | Are resources acquired, managed and released correctly? | Tier 1, Resource lifecycle |
| Compliance | Does it satisfy applicable policies, standards and obligations? | Tier 2, Compliance |
| Scope | Is the change appropriately bounded? | Tier 3, Necessity and scope |
| Evolvability | Does it preserve or improve future engineering options? | Tier 3, Long-term consequences |
| Documentation | Are relevant contracts, behaviours and decisions documented? | Tier 4, Documentation |
| Reversibility | Can the change be safely undone? | Tier 2, Reversibility; axes/config-and-flags.md |

## How far to investigate

Examine each axis along four dimensions. An axis tells you what to investigate, and a dimension tells you how far to take it.

| Dimension | From → to |
|---|---|
| Depth | the changed lines → the component → the subsystem → the whole system |
| Breadth | the direct change → its callers → its dependencies → downstream consumers (other services, stored data, users, operators) |
| Time | immediate behaviour → the runtime lifecycle (startup, long runs, restart, upgrade, rollback) → long-term consequences |
| Conditions | normal operation → edge cases → failure conditions → adversarial conditions |

For example, a security review doesn't stop at the modified function. It examines the callers, the trust boundaries, the system-wide effects, the lifecycle, and the behaviour under attack.

How far you go follows the risk. A change to authorization, money, stored data or concurrency goes to the far end of every dimension. A rename or a wording fix can stop early. The workflow carries each dimension:
- step 3 (context) carries breadth and depth;
- the lifecycle walk (step 4) carries time;
- each finding's failure scenario (step 5) names the conditions it needs.

Where you stopped short on a dimension that the change's risk called for, say so in the coverage note (for example, "Breadth: downstream consumers in other repositories not checked").

The classification of each finding (severity, likelihood, confidence, blast radius, actionability and attribution to the change) is in `reporting.md`, "Classifying a finding".

---

## Tier 1: Is it right?

### Correctness and logic
- Boundaries: empty, single element, max size, zero, negative, overflow, NaN, unicode and multi-byte strings, time zones, DST, leap days. In a function that enforces a size limit, check every return arm, including the empty, EOF or zero-length success arm.
- Off-by-one in loops, slices, ranges and pagination (inclusive versus exclusive).
- Inverted or incomplete conditionals. Check `&&`/`||` precedence and De Morgan errors.
- Null, undefined or missing values on every new path, including optional fields from external input.
- A failed read is not an empty one. An error, a zero-length or truncated file, or data that doesn't parse must not be treated as "nothing stored" or "deleted": the next write then replaces the real data, or the user is told their data is gone. Find every place that turns a read failure into an empty value (`unwrap_or_default()`, `?? []`, `except: return {}`), and check that the writer can really leave that empty state.
- Equality semantics: reference versus value, float comparison, case sensitivity, locale.
- Matching by a shortened name: a key compared after dropping its namespace (the last part of a dotted ID, a file's basename, a short rule or package name) also matches same-named items from another source. Compare the full identity, or refuse a short name that more than one item has.
- State machines: every transition handled, no unreachable or stuck states.
- Copy/paste slips: a variable reused from the block above when it should be the new one.
- Unit mismatches at every boundary: cents versus whole units, ms versus s versus ns, bytes versus KiB versus KB, degrees versus radians. Read the callee's definition or the config key's documentation for the unit; a bare `timeout=30` or `amount=1999` says nothing.
- Precision across boundaries: 64-bit integers (IDs, nanosecond timestamps) sent as JSON numbers to JavaScript lose precision above 2^53; a narrower column, field or type truncates.
- Integer division where a fraction was meant; percentages stored as 0–1 in one place and 0–100 in another.
- Separators inside values: where a value is written into a format that separates by newline, space, tab or NUL (a line-based batch protocol, a header, a CSV row, a log line), what if the value contains that separator, or a lone `\r`? Reading it back must give the same value, or the value must be refused or sent another way. Two readers of the same data must treat `\r\n`, a bare `\r` and a missing final newline alike.

### Intent fidelity and completeness
- Does the change do what the description says, *completely*? Look for missed call sites, a rename half done, a flag added but never read.
- Is there unrelated change mixed in? It may be accidental (debug code, commented-out blocks, changed defaults).
- Has existing behaviour been removed or changed without that being stated?
- Completeness: does it solve the whole problem, or only the case in the issue? Check every entry point (API, CLI, UI, job, import), every input kind, every state and every platform the problem covers. Work left for later should be stated, with an issue, and not left for the reader to discover.
- Sets that gain a member: when the change adds an event type, error code, role, permission, state, config key, metric or feature flag, search the whole repository for the places that list the existing members. That includes switches and match arms, allow-lists, outbox and audit lists, tables in ADRs and docs, schema CHECKs, client enums and tests that "try every" member. Each must include the new one, or leave it out on purpose and say so. A list that should now name it and doesn't is a finding, ranked by what someone relying on that list does wrong.
- Requirements: does it meet each requirement it cites or closes, clause by clause (`SKILL.md`, step 1)? A requirement that is only half met, while the PR claims all of it, is a finding.
- The change's own design: where the PR adds or edits an ADR, spec or design doc, check the code against it rule by rule, as well as the doc against the code. A rule the doc states that the code doesn't follow (a session kind handled differently, a scope left out) is a finding, whichever of the two is wrong.
- Assumptions: list what the new code takes for granted about its inputs, callers, ordering, environment and the data already stored (a field is never null, a caller already checked ownership, rows are unique, it runs once). Find where each one is guaranteed: a type, a constraint, a check upstream, a documented contract. One that nothing guarantees is a finding when a realistic input or state breaks it.
- Scope with a concrete cost: report a change that bundles parts which must deploy or roll back separately (a destructive migration with an unrelated feature, a risky behaviour change inside a large mechanical refactor that hides it from review), as a `[P4] MINOR (Quality)` finding naming that cost. Size alone, or a different way of splitting the work, is not a finding.

### Error handling and failure modes
- Swallowed errors (empty catch, ignored return codes, `_ =` discards).
- Fail-open versus fail-closed: on error, does an auth or permission check deny?
- Partial failure: if step 2 of 3 fails, is state consistent? Is there cleanup or a rollback? What did the earlier steps leave behind (a pending grant that blocks all later work)? Does the error path still do what the success path does afterwards (halt the work whose authority the half-done change already withdrew)?
- Two-phase changes (a record plus the real thing it describes: ACL, file, external API): which is written first, and what does a crash between them leave? Where the real thing enforces and the record only states intent: widen by recording, then applying; narrow by applying the revoke, then recording. Effective state must never exceed the recorded one after a crash, and recovery must be able to finish or undo the change. If anything authorizes from the record itself, make the writes atomic (transaction, compare-and-swap) or name the authoritative side and its recovery.
- Replay and recovery: code that rebuilds state from a journal, log or events must be at least as strict as the writer that produced each record (its version's rules, within the supported compatibility range). Reject transitions that writer never produces (a removal while dependents remain, a grant without the flags that justify it); legacy and hand-edited data is where this shows.
- External calls: timeouts set? Retries bounded, with backoff? Are retried operations idempotent? An "already done" check must test actual state, not compare the request with the recorded one, or a half-done state reads as complete.
- Outcome after the commit point: once the step that makes a change durable has run (the rename, the commit, the accepted request), a later failure (a directory sync, the read that builds the response) must not be reported as an ordinary failure. Sort each error path into three: nothing happened, it happened, or it may have happened. A caller told "failed" tries again, and the change is made twice. Where the outcome is unknown, say so, stop automatic retries (a model or job calling again), and read the state again before the same action is offered.
- Expected outcomes reported as faults: a race the code knows can happen (the session expired, or the person was disabled, between two steps of one call) should return the ordinary result (`NotFound`, `Conflict`, `Expired`), not `Internal` or `Invalid`. An `Internal` pages an operator and hides a real fault among the expected ones.
  - For each multi-step function, list the operations that can run at the same time on the same rows (grant and rotate, use and revoke, complete and expire). For each step after the first, ask what one of them could have changed since the step before.
  - Then follow how that failure comes out: a step that finds no row and turns it into `Internal` (`.expect`, `ok_or(Internal)`, an `unreachable!`), or a constraint or trigger error passed through unmapped. Check each pair separately; one finding of this kind doesn't cover the others.
- Error messages: useful to the operator, safe for the end user (no stack traces or internals), and right for every case that reaches them. Advice written for one caller ("create the file, then extend it with edits") misleads when a different tool or input lands on the same message.
- Fallbacks obey the limits they enforce: a refusal, placeholder or truncated result must itself fit the configured cap at the smallest supported setting, or the fallback fails exactly where it was meant to recover. A compact form that drops identifying fields (a call ID) loses its meaning when replayed later.
- Degraded results: when a fallback, failover or retry gives a result with weaker guarantees than the normal path (only part of what was asked, such as a listing cut short, or a model answer given without the tools it was meant to use), does the code that uses the result know? It must not act on it as it would on a full one: an absence in a truncated listing proves nothing, and an answer that never read the code is not a review of it. A fallback that is only slower, or takes another route to the same complete answer, is not degraded.
- Resource cleanup on *every* path, including error paths ("Resource lifecycle" has the detail).
- Fail safe: on an unexpected state, does the new code stop and leave things safe (deny, refuse, keep the old value), or carry on with a guess?
- Failure isolation: how far does a failure in the new code reach? Look for one bad input, tenant or message that stalls a shared queue, pool or worker, a panic or unhandled exception in a shared process, a retry loop that multiplies load on a struggling dependency, or a new hard dependency on a service the caller used to survive without.

### Resource lifecycle
- Every resource acquired is released on every path, error paths included. Resources include files, sockets, database connections and transactions, locks, temporary files and directories, threads, goroutines and tasks, timers, subscriptions and listeners, child processes, and native or GPU handles.
- Ownership: one clear owner releases each resource. Watch for a double close, a use after release (a closed connection returned to the pool), and a handle stored where nothing ever closes it.
- Bounds: pools, queues, caches, buffers and per-request allocations have limits. Check what happens at the limit: wait with a timeout, or refuse. Hanging forever or growing without bound is a finding.
- Slow leaks: per-request registrations never unregistered, a map keyed by request or session that never shrinks, a background task started per call. These only show after hours of running.
- Shutdown: work is flushed and resources closed when the process stops (`axes/load-and-shutdown.md`).

### Concurrency and state
- Check-then-act races (exists → create, read → modify → write without a lock or CAS).
- Checks above a retry: a check made once per request (the permission still holds, the data may still be sent) doesn't cover a lower layer that sends the same request again later (a transport reconnect, a queue redelivery, an outbox resend). Find where the request can go out again without passing the check, and either repeat the check there or state the window.
- Readers count: a lock that only writers take leaves readers to see a half-replaced file, or to fail on one being replaced. Walk each step of the writer and ask what a reader sees then, on every supported platform (`axes/cross-platform.md`).
- Shared mutable state across threads, requests, goroutines or async tasks.
- Lock ordering (deadlock), locks held across I/O or awaits. Write down the order in which each transaction or code path takes its locks, implicit ones included: a database foreign-key check locks the referenced row, a trigger takes whatever its body takes, and an advisory or application lock taken in a helper counts too. Then compare each pair of paths that can run at once. Two paths that take the same two locks in opposite orders can deadlock, and a comment that says "none deadlocks" is a claim to check this way.
- Async ordering assumptions: un-awaited promises or tasks, fire-and-forget that loses errors.
- Caches: invalidation on write, stampede, stale reads after update, and entries that outlive the permission that allowed them (see "Revocation and derived data", under Security).
- Saved conclusions and their inputs: a result kept for later (a finding, a cache entry, an approval, a computed status) must be checked again when anything it was worked out from changes, not only its own file, key or record. A conclusion about a caller can be made wrong by a change to its callee alone.

### Data integrity
- Invariants: for each rule the data must obey (uniqueness, references, ranges, legal states, totals that must balance), find where it is enforced. A database constraint or trigger holds against every writer. A check in application code races, and any other writer or a raw script bypasses it.
- Transactions: writes that must happen together are in one transaction, or in a sequence that is idempotent and can resume. A read that decides a write is in the same transaction, at an isolation level or with a lock that keeps it true.
- Consistency across stores: when a write goes to the database and also to a cache, search index, queue, file or another service, what makes them agree? And what repairs them when they diverge (`axes/messaging.md`, `axes/caching.md`)?
- Normalisation before comparison: case, Unicode form, whitespace, time zone and units are settled before a uniqueness check or join. Otherwise two spellings of one value both get in.
- Deletes and cascades: what else is removed, orphaned or left pointing at nothing?
- Retried writes are idempotent: a retry, a replay or a double submit must not write twice.

### Blast radius
- Every caller of a changed signature, behaviour, default or return value. Find them; don't assume.
- Changed defaults: who relied on the old one?
- Shared code (utils, base classes, middleware): the change applies to every consumer, not only the one the author had in mind.
- Sibling implementations: where several implementations take the same input (provider adapters, storage backends, platform ports, parsers for two wire formats), follow the unusual input the change is about (malformed, oversized, empty, an object where a string belongs) through each one. They should reach the same outcome, or the difference should be stated. A rule added in one adapter often leaves another rejecting, or accepting, that input before the new rule runs. Guards too: when a new path creates or changes a guarded resource, list the other paths that do (add, update, remove, replay or recovery, import; CLI, UI, API) and compare checks: one the older paths make and the new one omits is a finding if it guards an invariant the new path can also violate (a uniqueness check does not apply to a removal). For overlap, containment or uniqueness between two kinds of record, check both creation orders. Sibling queries too: where several queries in a module read or change the same rows, put their `WHERE` clauses side by side. A filter that one of them needs, such as live rows only, this tenant only, or the parent still active, usually belongs in the others. One that has it while a new sibling lacks it is a finding.
- Copies of one rule: the same rule often lives in several places, such as a client-side check of a server rule (trimming, size limits, allowed characters), a mock or fake backend the UI tests run against, and a port of the same logic in another language. Put each copy beside the code it mirrors and compare them at the edges: Unicode whitespace, multi-byte limits, the empty case, error and conflict responses, and derived fields recomputed on each read. Skip lists are copies too: a check's own exclusions must be exactly those of what it guards (a suppression check that skips every `third_party/` folder, while the scan skips only one). A copy that disagrees makes the UI offer what the server refuses, or lets tests pass against behaviour production doesn't have. Docs and ADRs are copies too ("Documentation", below).

## Tier 2: Is it safe to ship?

### Security
- Injection: SQL, shell, LDAP, template, header, log and path, wherever untrusted data meets an interpreter.
- Least privilege: new roles, grants, tokens, scopes, service accounts, file modes or container capabilities that are wider than the code needs; a new dependency or integration that gets access it doesn't use. Name the narrower one that would do.
- AuthN/AuthZ: is the check present on *every* new endpoint or action? Object-level authorization, not only "logged in"? A data-layer function that changes one object by its ID alone (`revoke_session(id)`) leaves every caller to check ownership, and one forgotten check lets a person act on a colleague's object. Where the owner is known, take it as a parameter and put it in the `WHERE`.
- **Who writes what a guard compares.** When code claims to enforce a rule against some actor ("the database holds this whatever core does", "the server checks this, not the client"), list every value the check reads and find who can write each one: which role, service or request field. A check that compares two values the same actor supplies holds nothing against that actor. Check the docs and comments that claim the guarantee against what really holds. A suggested fix must pass the same test: recording the value somewhere else the actor also writes moves the problem, and doesn't close it.
- Revocation and derived data: once a permission, grant or setting is withdrawn, is anything saved or derived from it (cached tool results, saved output, summaries, replayed history) still used or sent? Check at use time, for every derivative and source type; bind to the item's identity, not its name (remove A, add B under the same name); re-check inside long loops, not only at the start. Revocation must also reach what is still under way and will produce a new instance: a half-done sign-in, a pending approval, an unused one-time grant or a queued job. And a child refused only because its parent is disabled or suspended comes back when the parent is re-enabled, unless the change revokes it or refuses anything older than the parent's last state change.
- Approval binding: what a person approves (a step-up, consent screen, signature, confirmation code) must name the exact action, target and amount before they approve, stored where it can't change. Completing the approval must require a match, and must not take the action from the completing request. The prompt the person sees should show what they are approving.
- Shown as approved: text a person reviews before it is saved, sent or run (a model's proposed memory, a command, a message) must be shown with invisible and control characters made visible: zero-width and bidi characters, and text that imitates the display's own escapes. The bytes saved must be the bytes shown. A display that hides characters, or trimming and normalizing after approval, lets a model or an attacker get text past the reviewer.
- Trust boundaries: is client-supplied data trusted for prices, roles, IDs or redirects?
- Secrets: hard-coded keys, secrets in logs, errors or URLs, overly broad tokens. Redaction, sanitization or validation applied per chunk, slice, page or frame misses a value split across the boundary.
- Unsafe deserialization, XXE, SSRF (user-controlled URLs fetched server-side), open redirects.
- Path traversal on any file path built from input. The command-line arguments and environment of a tool that CI jobs or agents run count as input in two cases. One is when they can carry less-trusted data: a workflow input a PR controls, or a command an agent builds from PR content. The other is when the project enforces an analyser that flags them, such as SonarQube's `pythonsecurity:S8707`; the gate rule in `reporting.md` then ranks the finding. In either case, follow the answer the project already uses: resolve the path and require it to stay under a work folder, or take no path arguments at all. Otherwise, a path argument from a trusted caller is not a finding.
- Crypto: home-grown schemes, weak algorithms, non-constant-time comparison of secrets, predictable randomness. The policy is post-quantum: classical-only public-key cryptography (RSA, ECDH, X25519, ECDSA, Ed25519) is not accepted. Anything below the strongest standard choice (ML-KEM-1024, ML-DSA-87, AES-256, SHA-384 and above) needs a written justification: either the spec or counterpart allows nothing stronger, or a measured performance cost. `axes/cryptography.md` has the table, the justification rules and the checks.
- Output encoding: XSS where data reaches HTML or JS contexts.
- DoS vectors: unbounded input sizes, regex backtracking (ReDoS), unbounded loops or recursion on input.

### Dependency management
- Each new dependency must be needed: check that the standard library or an existing dependency can't already do it. It should also be maintained and widely used, carry a licence compatible with the project's, and be pinned in the lockfile. Check it comes from the expected registry under the expected name (typosquats), and turns on only the features it needs.
- Weigh what it brings along (transitive dependencies, install scripts, native code) and any open security advisories. For an upgrade, read the changelog for breaking changes. `axes/dependencies.md` has the detail.
- An upgrade changes code the diff does not show. Compare the dependency's public API and behaviour between the old and new pins, and find every use of what changed in this repository, including tests and code compiled only for some platforms, features or configurations (`axes/dependencies.md`, "Upgrades").
- When the upgrade moves a contract to a new form (a handler that now accepts only a new variant and treats the old one as something else), search the dependency itself and this repository for every remaining producer of the old form that can still reach the new consumer: its CLI, automation and agent commands, scripted test doubles, other services. A producer left behind fails silently.

### Compliance
- Find the policies, standards and obligations that apply to this code, including the ones nobody linked or cited (`project-rules.md` has how to find them and pick their rules by area). Look in the repository's docs, control or traceability matrices, PR template and decision records. They include:
  - a security baseline or control set (OWASP ASVS, CASA, SOC 2 controls);
  - regulation of the data the code handles (GDPR, HIPAA, PCI DSS);
  - licences;
  - accessibility (WCAG) for UI;
  - organisation policies, such as this skill's cryptography policy;
  - contractual terms (SLAs, data residency).
- Check that the change keeps each applicable control met, at the stricter of the outside standard's bar and the project's own. It should also update the evidence the project keeps (traceability, control mapping, crypto inventory, data inventory, threat model), and claim no control as closed that isn't by the project's own definition of met.
- Cite the obligation in the finding. A broken control ranks at least as high as the defect behind it.

### Contracts and compatibility
- Public API, CLI flags, config keys, environment variables, event and message schemas, file formats: is the change backward compatible?
- Serialized data at rest: can the new code read old data, and can old code (during a rollout or downgrade) read new data? Check the largest record the new code can write once encoded (escaping, multi-byte characters, framing), not a typical one: a raised size limit can produce records an older reader or another service rejects.
- Shared persistent files: a new value (an enum variant, tool name, record kind or field) written into a file that other features also read (a journal, an audit or approval log, a session manifest) can make the whole file unreadable for an older build that rejects unknown values. After a rollback, unrelated features then fail, even with the new feature switched off. Name each such file, and check that the change either keeps older readers working or says, in the changelog or decision record, that rollback isn't supported once the value is written.
- Enum or union additions: do consumers handle unknown values?
- Semver: does the change match the version bump?
- Tool and runtime versions: a flag, option or feature of an external tool, runtime or library (a `git` or compiler flag, a standard-library function, an API field) that the oldest version the project supports lacks. Where the project checks a minimum version, the tests and every code path must respect it too: a test fixture that uses a newer flag fails, rather than skips, on a version the code itself would refuse.

### Portability
- Supported environments are the ones the project promises: operating systems, CPU architectures, language and runtime versions (a minimum Rust, Python, Node or Java version), database engine versions, browsers and devices. Find them in the README, the CI matrix and package metadata (`rust-version`, `python_requires`, `engines`).
- Look for new code that uses an API newer than the minimum supported version. Also look for platform-specific paths, line endings or shell syntax, assumptions about byte order or word size, and assumptions about locale or time zone. `axes/cross-platform.md` has the detail.

### Operability
- Can it be turned off (feature flag) or rolled back cleanly?
- Config: new settings documented, safe defaults, validated at startup.
- Deploy ordering: does this need a migration, infra change or another service deployed first?
- Operational burden: what does it leave someone to do by hand or on a schedule? Examples are rows that are never deleted, a key or certificate to rotate, a new alert with no runbook, a manual step in each deploy, or a queue someone must drain. Each one needs an owner and, where it can be automated, an issue.

### Observability
- Logs at the right level, and metrics or traces on the new path, with enough context to debug an incident.
- Diagnosis: when the new path fails in production, can an operator tell what failed, for whom and why, from the logs, metrics and errors it leaves? An error swallowed into a generic one, or a refusal with no reason, costs hours in an incident.
- Signals for the new failure modes: a metric or alert for each way the new path can fail that someone must act on. Security-relevant actions need an audit record.
- Logs don't leak personal data or secrets, and aren't so noisy that they bury the signal or cost money.

### Reversibility
- Revert the code after it has run in production: does the old code still work with what the new code wrote? That includes data formats, schema, config, cache entries and messages already queued.
- One-way effects can't be reverted with the code:
  - emails and notifications sent;
  - payments;
  - calls to external services;
  - data deleted or rewritten in place;
  - keys rotated;
  - identifiers or URLs published.

  Each needs a recovery plan, or a flag that keeps it off until it is proven. A one-way door the PR doesn't call out is a finding or a question.
- Risky behaviour has a kill switch or feature flag, and the flag's off path is tested.
- Migrations: a down step, or a stated forward-only plan (`axes/data-migrations.md`).

## Tier 3: Is it the right change, made the right way?

Tier 3 findings are judgements, so they need the most care. Name the concrete cost (a bug it will cause, work it will create, a decision it blocks) and the evidence for it. Rank by that cost, usually `[P4] MINOR (Quality)`. Ask a question when the deciding fact is the author's to give (why this is needed, whether a trade-off was intended). A different but equally good approach is not a finding.

### Necessity and scope
- Is the change needed? Check the problem it solves is real and still open: the linked issue, a failing case, a requirement. A change whose problem the codebase already solves (an existing capability or config that does it), or that solves a problem nobody has, is a finding or a question. So is a change that is tidy but out of proportion to its value.
- Root cause or symptom? A change that suppresses an error, retries a failure or special-cases an input without explaining why it happens usually leaves the cause in place. See "Architecture and altitude".
- Proportion: is the amount of new code, configuration and concept in line with the problem? A framework, plugin point or abstraction for one case is a cost every later reader pays.
- Every part relevant: each file and hunk should serve the stated objective ("Intent fidelity" covers unrelated changes mixed in).
- Size for review: a change too large to review well hides defects. Report it only with its cost: the parts you could not review in full (in the coverage note), or the seams along which it splits into changes that each deploy, roll back and review on their own. Then it is a `[P4] MINOR (Quality)` finding. Size alone, or a split that is only different, is not a finding.

### Performance and scalability
- Algorithmic: nested loops over growing collections, repeated linear scans that should use a map or set.
- N+1 queries or calls in a loop; missing batching.
- Work in hot paths that could be hoisted, cached or done once.
- Unbounded growth: caches without eviction, lists that grow per request, unbounded queues.
- Blocking I/O on event loops or UI threads.
- Over-fetching (`SELECT *`, full objects when you need IDs), missing pagination.
- Scale: work out the cost at ten and a hundred times today's data and traffic, not only at test size. Look for per-request work that grows with total data (a count of all rows, a scan of every tenant), and fan-out per item.
- Contention: a hot row, a global or per-tenant lock, a single counter or sequence, or one queue partition that every request now passes through. These serialize under load even when each call is fast.
- Cost: new paid calls, storage that only grows, or log and metric volume per request (`axes/cloud-cost.md` has the detail).
- But: don't flag micro-optimizations in cold code. Only flag a real cost on a real path.

### Architecture and altitude
- Is the fix at the layer where the problem originates, or patching a symptom downstream?
- Does it belong in this component, layer or service? Check the project's stated architecture (ADRs, `AGENTS.md`, dependency rules such as a crate-edge or import-layer check) and what each module is for.
- Boundaries: does it respect the allowed dependency directions, and keep each component's data and invariants inside it? Watch for a lower layer that now imports a higher one, a service that reads another's tables, or a module reaching past an interface into internals.
- Coupling: a new dependency between components that used to be independent, shared mutable state, or a type or format that leaks one side's internals to the other. Name what will have to change together from now on.
- Separation of concerns: one function or module that now mixes policy with mechanism, I/O with logic, or two unrelated responsibilities.
- A special case added where the general mechanism should be fixed, or the general mechanism changed when a local fix would do.
- Logic placed in the wrong layer (business rules in controllers or UI, I/O in domain models).
- Workarounds for a bug in your own code that should be fixed at the source.

### Duplication and reuse
- Copy-paste within the diff.
- Reimplementation of a helper or utility that already exists in the repo or standard library (search before flagging).
- Parallel structures that will drift (two lists of the same thing that must stay in sync).

### Simplicity and over-engineering
- Is this the simplest solution that meets the requirements? If a much smaller change (an existing mechanism, a config value, a few lines in the right place) would do the same, name it.
- Abstractions with one implementation and no clear second coming.
- Configurability or extension points nobody asked for.
- Dead code, unused parameters, leftover debug code. Search the whole repository and every build target (including registration tables, routes, reflection and macros) before calling code dead; a static analyser's "unused" alert is a lead, not proof.
- The reverse: clever one-liners that should be boring and readable.

### Consistency
- Follows the project's written coding, testing, API and naming standards, and the nuances in the changed directory's own `AGENTS.md` (`project-rules.md`).
- Matches the codebase's established patterns for errors, logging, naming, file layout and dependency injection.
- Doesn't introduce a second way of doing something the codebase already does one way.
- Follows the rules that recent commits applied to sibling code, where their reason applies. A sibling changed "for Sonar Sxxxx" sets the rule for new code that the same analyser rule would flag. A sibling that dropped its file argument because it only ever reads one fixed file does not forbid a file argument in a tool that needs one: check the path the way the project does instead (`SKILL.md`, step 3).

### Readability and maintainability
- Names say what things are. Functions do one thing at one level of abstraction.
- Comments explain *why* (constraints, non-obvious decisions), not *what*.
- Magic numbers or strings named.
- Intent explicit: a reader can tell what the code is for and which behaviour is deliberate, without the PR description. An important rule enforced only by an unexplained condition will be "simplified" away.
- Complexity in proportion to the problem: nesting, state and indirection that the problem doesn't need.
- Future change: does it make the next likely change easier or harder? Examples that make it harder are a hard-coded list that each new case must edit in several places, an implicit ordering dependency, or a test that breaks on any refactor.
- Technical debt: debt the change takes on knowingly (a shortcut, a TODO, a known gap) should be stated and tracked in an issue, not left in a comment. Debt it pays off is worth noting in the review too.
- Removable: anything the change could simply delete, such as a flag that is always on, a fallback that can't happen, or a wrapper that adds nothing.

### Long-term consequences
- Direction: does it move the system the way its ADRs, roadmap and architecture docs say it is going, or against them?
- Precedent: would we be comfortable seeing this pattern copied across the codebase? New code is copied. A shortcut taken once (a raw query past the access layer, a permission check in the UI only) becomes the template for the next ten changes.
- Future decisions: does it close off options without saying so? Examples are a public format, an identifier scheme or a dependency that is hard to undo, or a default other code will come to rely on.
- Obligations: does it create work for another team, service or component (a consumer that must change, a new on-call duty, a migration someone else must run)? Is that written down where they will see it?
- Trade-offs: is each trade-off the change makes deliberate and recorded (in the PR, an ADR, a comment)? An unrecorded trade-off is a question. A recorded one is not a finding, unless it breaks a requirement or security invariant.

## Tier 4: Is it verified?

### Testability
- Can the new behaviour be tested in isolation? Look for hidden dependencies (the clock, randomness, the network, the file system, the environment, global singletons) that a test can't control. Look also for side effects mixed into logic, and results that vary between runs. Code that can only be tested end to end, or only with sleeps, will be undertested: name the seam that would let it be tested (pass the clock in, split the pure part out).
- What matters must be observable to a test (a return value, stored state, an event or error), not only a log line.

### Tests
- Does a test exercise the new or changed behaviour? Would it *fail* if the change were reverted? Search the whole test tree (unit, integration, conformance) for the function, endpoint or scenario before reporting a test as missing.
- Edge cases from tier 1 covered, not only the happy path.
- Over-mocking: the test mocks the very thing it should be testing.
- Persistence round trips: a test of replay, restore, resume or migration must reload from storage (close and reopen, restart, a fresh reader) before it asserts. Reusing the object that did the writing passes even when nothing, or the wrong thing, was written.
- Flakiness sources: time, randomness, ordering, network, shared global state, sleeps.
- Concurrency tests observe, not assume: a test of waiting, locking or ordering that releases after a fixed sleep passes whether or not the other side ever waited. It should see the contention (the second party recorded as blocked, a barrier reached) before it releases.
- Test names describe behaviour; assertions are specific (not just "no exception").
- Behaviour, not implementation: tests should assert what callers can observe (outputs, stored state, errors, events), not private calls, call counts or internal structure, unless that is the contract. A test pinned to internals fails on a correct refactor and passes a wrong one.
- Bug fixes come with a regression test.
- Every guard is reached by a test. For each branch of code that enforces a rule (a trigger branch, a permission check, a validation arm), find a test that fails if that branch is deleted. A test that an earlier layer refuses first (a column grant, a `NOT NULL`, a type check, a different guard) never reaches the branch it is named after. Check the error the test expects: a test that asserts only "it failed" (`is_err()`, `assertRaises(Exception)`, `toThrow()`) passes when the wrong layer refuses. Assert the exact error, code or constraint name.

### Evidence for claims
- Behaviour the PR claims ("tested against PostgreSQL", "mutation checks failed as expected", "no change in latency", "fuzzed for 5 minutes") should have evidence you can see: a test in the change, a CI job that ran it at this revision, a benchmark in the description. A claim whose evidence is only the author's word is fine for a person's review, but say what you could not confirm. A claim that the visible evidence contradicts is a finding.
- Coverage of the gates: CI jobs that skip on pull requests (sanitizers, fuzzing, slow suites) leave their claims unproven for this revision. Name them in the coverage note.
- A leg that builds or tests a platform, target, feature set or configuration, and was skipped, cancelled or never ran at the pinned head (one gated on a label, a path filter or a manual trigger), leaves every part of the change that only it would build unverified. Check that code by reading (`axes/cross-platform.md`, "Platform-gated code and skipped CI legs") and name the leg in the verdict, not only in a process note.

### Weakened verification
The change can make the existing safety net weaker as well as adding to it. Check every edit to tests, test config and CI in the change set, not only new tests:
- Tests deleted, skipped (`skip`, `xfail`, `@Disabled`, `t.Skip`, `it.skip`, `#[ignore]`) or commented out. Deleting a test whose subject the change also deletes is fine; deleting or skipping a test of behaviour that still exists, especially one that was failing, hides a regression.
- Assertions loosened: an exact value replaced by "not null", "contains" or a wider tolerance; an expected error removed; an `assert` turned into a log line.
- Expected values rewritten to match new output: snapshot and golden files regenerated wholesale, or expected numbers edited, in a change that does not mean to change that behaviour. Each changed expectation needs a reason the intent covers.
- Tests rewritten from one form to another: when many tests move from variant, type, function or contract `X` to `Y` (`Paths` becomes `Saved` across dozens of tests), the code under test now expects `Y`. Search the repository and the upgraded dependencies for every remaining producer of `X` that can still reach the new consumers: CLI, automation and agent entry points, scripted test doubles, other services. The rewritten tests no longer exercise those producers, which is how the old form survives.
- Flakiness hidden rather than fixed: retries, longer sleeps or `rerun` markers added to a test that sometimes fails, without finding why.
- CI and tool config: `continue-on-error`, `|| true`, `allow_failure`, a check removed from the required list, a coverage or lint threshold lowered, a rule disabled, files added to an exclude list, a type checker relaxed (`strict` off, a new blanket `ignore`).
- Mocks widened so the test no longer touches the code under change.

### New checks and gates
A scanner, linter, guard script or required job the change adds is verification too, and can be weak from the start:
- A check that can pass without checking. List every way the tool can examine less than it should and still succeed: timeouts and per-file or per-rule thresholds after which it skips the rest, parse errors, crashes reported as warnings, files skipped or excluded, zero targets found, a severity or rule-set filter that drops results. Each must fail the job, or be stated as a known limit where the gate's users will see it.
- A wrapper around another tool's syntax. Code that pre-checks or re-implements what another tool reads (suppression comments, ignore files, config syntax, rule IDs) must agree with that tool's own parser at the pinned version: case, word boundaries, comment forms, what a bare form means, path scope, and the namespace of identifiers. Read the tool's source or documentation for that version, not the wrapper's idea of it. Where the two disagree, the gap is what the gate lets through.

### Documentation
- README, API docs, changelog and migration notes updated for user-visible changes.
- Comments and docstrings near edited lines still true.
- **Every factual claim the change adds or edits is true.** Prose in docs, ADRs, changelogs, runbooks and agent files (`AGENTS.md`, `CLAUDE.md`) states a contract: error and status codes, limits and sizes, file names and paths, config keys, defaults, preconditions, which cases succeed and which fail. An "always", "never" or "strict" claim must survive the exceptions the code deliberately makes (rounding up to a whole character). List the concrete claims in each changed paragraph and check each one against the code or decision record it describes, at the layer it describes (`verification.md`, "Doc claim checked at the wrong layer"). Treat these docs as part of the code change, not as prose to skim.
- Claims outside the docs folder count too: the PR description, code comments that state an invariant ("none deadlocks", "the database, not core, ties a session to it"), migration headers and test names. So do the issue the PR closes and the requirements it cites (`SKILL.md`, step 1). Check each one against the code. A wrong claim in a security or threat-model document is ranked by what someone who trusts it will skip.
- Recovery, upgrade and migration steps: walk them against the code. Does doing exactly what the doc says reach the promised state? A step that leaves out something the code also reads (rotated archives, a cache, a second config location) leaves the operator stuck while believing they followed the fix.
- Compatibility and limit claims hold at the boundary, not only in the typical case ("an older build can open it" must survive the largest record this build writes).
- Statements that must agree do: a changelog entry with its neighbours and the version bump, a summary (`README`, `AGENTS.md`) with the detailed doc, a doc with the ADR it cites. A summary that drops a condition is the version readers act on. For a fact the change states or edits, grep its term in every doc, not only the docs in the diff, and compare each statement.
