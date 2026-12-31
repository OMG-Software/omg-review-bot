# Axis: Access (Sign-in, Sessions, Tokens, Permissions and Approvals)

Load when the change signs people in or out, issues, checks or revokes sessions, tokens, API keys, roles, permissions or grants, asks a person to re-authenticate or approve an action (step-up, MFA, consent), or enforces any of these in the database (triggers, row-level security, grants). Use with `review-angles.md`, whose Security section has the general rules. `axes/web.md` covers cookies and CSRF at the HTTP layer.

Every finding here needs an attacker who can actually reach the path. Name them: a thief who has one factor, an insider with the core service's database role, or a colleague in the same tenant. Name what they already hold too.

- **Who each check trusts.** For every check that grants access, list the values it reads and who can write each one (the request, the core service, another role, the database itself). A check that compares two values from the same writer holds nothing against that writer. Check every doc, comment and threat-model sentence that states the guarantee ("the database, not core, ties …") against what really holds.
- **Where authority comes from.** A session, token or grant should come only from a completed proof (a sign-in, a step-up) of the same person, client, tenant and origin, used once. Check that each of these is bound, and look for a path that opens one from a proof that was never completed, that another transaction completed, or that is already used.
- **Revocation reaches everything that grants access.** "Sign out everywhere", a password or factor change, disabling a person and suspending a tenant must end:
  - live sessions;
  - refresh tokens;
  - API keys the person issued, where policy says so;
  - unused one-time grants;
  - sign-ins and approvals still under way, which would mint a fresh session after the revocation.

  Check what each of these does when it completes after the revocation.
- **Reversible states.** A session refused only while its person is disabled, or its tenant suspended, comes back when they are re-enabled. That includes the stolen token that was the reason for disabling them. Revoke at the change, or refuse anything opened before the parent's last state change. Check that sign-in completion and session opening apply the same rule as lookup.
- **Every path checks the same state.** Lookup, refresh, rotate, step-up, grant and use should all require an active person and an active tenant (or say why one doesn't). A path that skips the tenant join is a way around a suspension. Sign-out and revoke may work in any state, since they only take access away.
- **Approvals bind the action before approval.** A step-up or consent must record the exact action, target and amount when it starts, keep it where it can't change, and require the completion to match it. It must not take the action from the completing request. The person must be shown what they approve. If a requirement asks for two factors, check where each one is verified.
- **One use, short life.** One-time grants, codes and nonces must be consumed atomically (a conditional `UPDATE … RETURNING`, a unique constraint), so two concurrent uses can't both succeed. Check their expiry against the server's clock.
- **Fixation and rotation.** A new session ID on sign-in and on privilege change. A rotation that leaves the old token valid, or that two concurrent requests can both win, is a finding.
- **Limits and cleanup.** Caps on sessions, grants or batch sizes should count only live rows. Expired rows that are never deleted can fill a cap and push out the live ones it was meant to reach.
- **Object ownership at the data layer.** Functions that revoke, read or change one session, key or grant by ID should also take the owner, so a caller that forgets the ownership check can't touch a colleague's.
- **Elevated sessions.** Admin or elevated sessions need the stronger factor, a shorter life and their own origin or cookie. Check that a proof made on the ordinary origin can't open one, and that the person really holds the admin role at the moment it opens.
- **Tests that reach each guard.** For every branch that refuses access, a test must fail when the branch is removed. It must reach that branch rather than an earlier grant or constraint, and must assert the exact error.
