# Axis: Dependencies and Copied Code

Load when the change adds, removes or upgrades a dependency (a manifest or lockfile changes), vendors third-party code, or adds a file that carries a licence or copyright header. Use with `review-angles.md`.

- Is the new dependency needed? Is it a large package pulled in for a small function?
- Maintained, reputable, license compatible? Typosquat check on the name.
- Pinned or locked appropriately; the lockfile updated consistently.
- Transitive weight and security advisories.
- Copied or vendored code: a file pasted from another project, a gist or an answer site carries that source's licence. Check its header or origin against the project's licence and how the project is distributed (a copyleft file in a permissively licensed library that others ship). Vendored code also needs its licence text and attribution kept, and a note of where it came from and which version, so that its security fixes can be followed.

## Upgrades

A new version or revision of a dependency changes what the code that uses it does, though none of that code is in the diff. A lockfile change with a clean diff is not a clean change.

1. **Find both pins.** Read the old and new version or revision at the base and at the pinned head, from the file that records the version the build selects: the lockfile where there is one. Go has none. In a single module, read the `require` lines in `go.mod`: from Go 1.17 they list every module that provides a package the build uses, at the version the build selects, and the go command refuses to build when they don't (`updates to go.mod needed`). In a workspace (`go.work`), each module's `go.mod` lists only what that module requires, and the build uses the highest version any workspace module requires: read every workspace module's `require` lines at both revisions and take the highest (`go list -m all` from the workspace gives the selected versions, but runs the Go toolchain). `go.sum` is not a pin: it keeps checksums for every version it has seen, so the old version can stay there after an upgrade. A `replace` directive in `go.mod` or `go.work` sets the source the build compiles: read those at both revisions too, and treat a changed replacement target (another local path, fork or version) as a pin change, even when the `require` line is unchanged. Other ecosystems override in the same way (`[patch]` in `Cargo.toml`, `overrides` and `resolutions` in `package.json`). A git dependency pins a commit (`source = "git+…#<sha>"` in `Cargo.lock`, a pseudo-version in `go.mod`, `resolved` in `package-lock.json`); a manifest that names only a branch still moves the lockfile.
2. **Compare the dependency between the two pins.** Compare the source the build compiles at each one: the replacement target where a `replace` or override applies, not the version it replaces. Read the changelog and release notes for every version in between. Where there are none (a git revision, an internal library) or they are thin, read the source diff between the two pins (`git diff <old>..<new>` in a clone of the dependency, or `gh api repos/<owner>/<repo>/compare/<old>...<new>`). Release notes leave out what their authors didn't think was breaking.
3. **List what changed in its public API and behaviour:**
   - items removed or renamed;
   - new required trait or interface methods, and methods removed from a trait or interface this repository implements;
   - changed signatures, generic bounds, associated types and error types;
   - new, renamed or split enum variants, and variants whose meaning changed;
   - functions that now accept or refuse different inputs, or give a different outcome for the same input (an answer that used to mean "saved" now handled as "cancelled");
   - changed defaults, feature flags and minimum toolchain or runtime versions.
4. **Find every use of each item in this repository:** production code, tests, examples, build scripts, and code compiled only for some platforms, features or configurations (`axes/cross-platform.md`, "Platform-gated code and skipped CI legs"). A local build or a passing CI run compiled only the configurations it targeted.
5. **Follow each item through the dependency's other parts.** A consumer that moved to the new form is only right if every producer moved too. Find each other part of the same dependency (its CLI, agent and automation commands, helper packages, test doubles), and of other dependencies, that feeds or consumes the changed item, and check that it moved with it. A producer left on the old form while the consumer accepts only the new one fails silently (`review-angles.md`, "Weakened verification").
6. **Check what moved with it.** A lockfile that moves one dependency often moves others; give each the same treatment, in proportion to how much this code uses it.

A use that the upgrade breaks is a finding against this change (`introduced`), at its own severity, even though the line that breaks is outside the diff. Where you can't read the dependency at one of its pins, record that in the step ledger and under **Not covered**.
