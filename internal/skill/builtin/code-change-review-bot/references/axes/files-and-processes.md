# Axis: Files and Processes

Load when the change reads or writes files at paths that come from input or configuration, accepts uploads, extracts archives, creates temporary files, changes file permissions, or starts child processes or shell commands. Use with `review-angles.md`, whose Security section has path traversal and injection in general. `axes/cross-platform.md` covers paths and line endings across operating systems.

- **Path containment.** Resolve the path (`realpath`, `filepath.EvalSymlinks`, `Path.resolve`) and then check that it stays under the intended root. Checking the string before resolving it misses `..`, absolute paths, Windows drive letters and UNC paths, backslashes, URL-encoded forms and symlinks inside the root.
  - Between the check and the open, another process can swap a path component.
  - Where it matters, open relative to a directory handle (`openat`) with `O_NOFOLLOW`, or open the file first and then check what was opened.
- **Shared directories.** Writing into a directory others can write to (`/tmp`, a shared upload folder) follows symlinks they planted. Create files with `O_CREAT | O_EXCL` and the language's secure temp API (`mkstemp`, `tempfile`, `os.CreateTemp`). Never use a predictable name.
- **Archive extraction.**
  - Reject entries whose names contain `..` or are absolute paths (zip-slip), and symlink or hard-link entries that point outside the destination.
  - Cap the total size, the entry count and the compression ratio, so a zip bomb can't fill the disk.
  - Don't keep setuid bits or other modes from the archive.
- **Uploads.**
  - Enforce the size limit while streaming, not after the whole body is read.
  - Work out the type from the content, not from the client's `Content-Type` or the file extension.
  - Store uploads outside the web root, under generated names.
  - Serve them with `Content-Disposition: attachment` and `X-Content-Type-Options: nosniff`, or from another origin.
  - Re-encode images that are served back to other users.
- **Permissions.** New files and directories get the narrowest mode that works: `0600` for secrets, and never world-writable. A process running as root sets the owner it means.
- **Atomic writes.** A file that must never be seen half written is written to a temporary file in the same directory, flushed (`fsync`), then renamed over the original. Concurrent writers need a lock.
- **Cleanup.** Temporary files and directories are removed on every path, error paths included, and disk use has a bound.
- **Subprocesses.**
  - Pass an argument vector, never a shell string built from input (`shell=True`, `sh -c`, backticks, `os.system`).
  - Put `--` before arguments that come from input, so a value starting with `-` isn't read as an option.
  - Run the program by its full path, or with a controlled `PATH`.
  - Pass a scrubbed environment: no secrets the child doesn't need, and nothing input can set that changes how it loads (`LD_PRELOAD`, `PYTHONPATH`, `NODE_OPTIONS`).
  - Set a timeout that kills the whole process group, and a limit on the output you read.
  - Check the exit code, and wait for the child so it doesn't become a zombie.
- **Privilege.** Child processes and file operations run with the least privilege they need. When dropping privileges, change the group before the user.
