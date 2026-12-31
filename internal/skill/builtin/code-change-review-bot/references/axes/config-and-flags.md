# Axis: Configuration and Feature Flags

Load when the change adds or changes configuration keys, environment variables, config files, defaults, how secrets are loaded, or feature flags and experiments. Use with `review-angles.md`, whose Operability section has config in general. `axes/public-interfaces.md` covers config keys as an interface others depend on.

- **Validation at startup.** Check each value's type, range and presence when the process starts, and fail with a message that names the key. Report or reject unknown keys, so a typo doesn't silently leave the default in place.
- **Safe defaults.**
  - A missing value falls back to the secure and conservative choice: off for risky behaviour, strict for checks.
  - Development settings must not reach production through a default: debug output, an authentication bypass, permissive CORS, test keys or verbose errors.
  - Check each default the change adds for every environment the project runs in.
- **Secrets.**
  - Load them from the secret store or the environment, never from a file in the repository.
  - Keep them out of startup config dumps, logs and error messages; redact them by key.
  - Prefer rotation without a redeploy.
- **Precedence.** The order in which flags, environment, files and defaults override each other is documented, and the change doesn't shift it silently. One key read in two places with two different defaults is a finding.
- **Reloading.** A hot reload is validated as a whole and applied atomically. Look for consumers that copied the old value at startup and never see the new one.
- **Documentation.** Each new key is documented with its type, default, unit and an example. Put the unit in the name where the project does (`timeout_ms`).
- **Feature flags.**
  - A new flag defaults to off, and is safe when the flag service can't be reached.
  - Both the on and the off path are tested.
  - Evaluate it once per request or transaction, so it can't flip partway through.
  - Targeting by tenant or user can't leak across them.
  - It has an owner and a plan for its removal: a stale flag is debt.
  - Where a flag guards a change to stored data, the off path must still read what the on path wrote ("Reversibility" in `review-angles.md`).
- **Experiments.** Assignment is stable per user, exposure is recorded where analysis needs it, and payloads carry no personal data beyond what the analysis needs.
- **Configuration as input.** Treat config that a less-trusted party can set (a user's settings file, CI variables a pull request controls, per-tenant settings) as input. Validate the paths, URLs, commands and patterns it holds.
- **Deploy order.** Every environment has the new key before code that requires it ships. Deployment files (Helm values, Terraform, compose files, CI variables) change in the same change or a documented earlier one.
