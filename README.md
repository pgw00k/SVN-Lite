# SVN-Lite

A single-machine, read-only SVN snapshot synchronizer. It uses the official `svn` CLI and never creates an SVN working copy or `.svn` directory.

## Requirements

- Go 1.22+
- Apache Subversion command-line client (`svn`) available on `PATH`
- Repository access configured through the normal SVN client auth/cache configuration

## Build

```powershell
go build -o svn-lite.exe ./cmd/svn-lite
```

```bash
go build -o svn-lite ./cmd/svn-lite
```

## Usage

```bash
svn-lite checkout --url https://svn.example.com/repos/project --revision 1000 --target ./project
svn-lite update --target ./project
svn-lite update --target ./project --revision 1200
svn-lite failures --target ./project
svn-lite info --target ./project
svn-lite remote-info --url https://svn.example.com/repos/project
svn-lite verify --target ./project
svn-lite changes --url https://svn.example.com/repos/project --from 1000 --to 1200
svn-lite reset --url https://svn.example.com/repos/project --revision 1500 --target ./project
```

The target directory must not already contain unrelated data for `checkout` or `reset`.
`update` overwrites locally modified files because this tool is designed for read-only deployment directories.

## Resuming an interrupted update

Use the same target to resume an existing session. The first command below saves the change plan in SQLite. It leaves the local revision and project files in place. The second command reuses that plan and applies up to ten effective paths at a time.

```powershell
.\svn-lite.exe update --target E:\MyProject --diff-only --debug
.\svn-lite.exe update --target E:\MyProject --batch-size 10 --workers 2 --debug
```

- A plain `update` performs both phases. An active session keeps its original base and target revision even if HEAD advances. Run `update` once more after that session commits to check for a newer HEAD.
- A new session first requests a recursive summary. After a transient interruption, SVN-Lite splits the unfinished directory into immediate changes and child directories. A completed directory leaves the SQLite queue permanently. An interrupted directory may replay entries, which are deduplicated by path.
- `--diff-retries 10` allows ten additional attempts per pending directory. Splitting the directory consumes the same retry budget. `--retry-delay 5s` sets the first delay, with exponential backoff up to one minute. `--diff-idle-timeout 2m` limits time waiting for more output from `svn diff` or `svn list`. A single large, flat directory can still exhaust its retry budget.
- Preserve `.svn-lite-tmp-r*-r*` and the root SQLite file when retrying. The session records completed directories and staged or applied operations. An interrupted legacy Diff session keeps its saved paths and starts with a shallow root comparison.
- The default `--prefetch=false` stages one batch at a time, plus any payloads waiting for a failed installation to be retried. `--batch-size` accepts 1 through 500 paths and defaults to 500. It counts operations, so a large file or a directory export can still require substantial space. Enabling prefetch can accumulate payloads across batches and is incompatible with `--diff-only`.

### When individual paths fail

`update` saves recoverable download, rename and deletion errors in the session database. It continues with other paths in the same and later batches, then makes one final pass over the remaining paths. Each download can use its own `--file-retries` allowance. Successful installs clear their error. A journal or database failure, failed rollback, cancellation or detected disk exhaustion stops the update.

Use `failures` in another terminal to list the latest unresolved errors while the session is active. A count of zero only describes errors recorded so far. If any remain after the final pass, `update` exits with an error and retains the previous revision and the session. Resolve any local conflicts and rerun `update` with the same target. It skips committed paths and reuses available downloads.

```powershell
.\svn-lite.exe failures --target E:\MyProject
.\svn-lite.exe update --target E:\MyProject --batch-size 10 --workers 2 --debug
```

On Windows, when an added SVN directory shares a local directory with a surviving case variant, the updater installs its distinct children individually. Ambiguous names are reported as `BLOCKED`. Keep using the current executable for sessions with these directory states. See [路径失败处理与 Windows 目录合并](docs/UPDATE-FAILURES.md).

See [Diff recovery and regression notes in Chinese](docs/DIFF-RECOVERY.md) for details. The version-specific sections below describe earlier releases.

## Important behavior and limitations

- `checkout` uses `svn export`; no `.svn` metadata is created.
- `update` gets a summarized change list and downloads the target revision's complete contents for changed files.
- Directories added/replaced are exported recursively. Deleted paths are removed.
- A manifest (`.svn-lite.json`) records the repository URL and revision. The optional `index` command builds a full file inventory in SQLite.
- Downloads use four workers by default, with a maximum of 32. A successful payload is marked `STAGED` immediately.
- Updates are serialized with a lock file beside the target directory.
- Before applying changes, SVN-Lite writes a transaction journal and copies the old manifest. On the next `update`, `verify`, or `info`, an interrupted transaction is rolled back before continuing.
- Files are replaced from same-volume staging paths; manifest replacement is performed after all file operations succeed.
- This protects against ordinary process termination and many interruption points. It is not a substitute for filesystem-level durability guarantees (for example sudden power loss or storage-controller write-cache loss).
- `verify` checks the current manifest against local files and reports missing, changed, and unexpected files. It does not repair files.
- SVN externals are not recursively synchronized. The tool reports their presence only indirectly through SVN's export behavior; configure your repository accordingly.
- SVN properties such as executable bits and symlinks are not fully reproduced. A symlink in the exported tree causes manifest generation to fail rather than silently treating it as a regular file.
- Windows releases new lock files when the process exits. For a legacy lock or a stale lock on another platform, confirm no SVN-Lite process is using that target before renaming the lock.
- The target directory should be treated as read-only by users/processes. `verify` detects content changes, but OS read-only permissions are not applied automatically.
- This initial implementation supports repository URLs accessible by the local SVN CLI. Credentials should be configured using SVN's normal auth mechanisms; passwords are not accepted as command-line arguments.

## Security

The tool validates every changed repository path against the configured repository URL and rejects paths escaping the target directory. Do not run it with untrusted repository URLs or untrusted local target paths without reviewing your deployment environment.

## V0.2 changes

- Bounded concurrent downloads (up to 8 workers).
- Per-checkout process lock.
- Persistent update transaction journal with automatic rollback on the next `update`, `verify`, or `info`.
- Recovery restores both changed paths and the pre-update manifest.
- `verify` now reports unexpected regular files and symlinks in addition to missing/modified tracked files.
- Unit tests cover path validation, change collapsing, manifest round-trip, rollback, and interrupted transaction recovery.

Build and tests:

```bash
go test ./...
go build ./cmd/svn-lite
```


## V0.2.1: attach an existing local directory

You can register an already-existing **plain exported directory** without downloading it:

```powershell
svn-lite adopt --target E:\ExistingProject --url https://svn.example.com/repos/project --revision 1350
```

This creates `.svn-lite.json` with a manifest of the current files. It does not create `.svn` and does not verify that the directory really matches revision 1350. The revision is an explicit operator assertion. Before relying on incremental updates, ensure the local files exactly match that revision.

Change the remote URL while keeping the currently declared local revision:

```powershell
svn-lite set-url --target E:\ExistingProject --url https://svn.example.com/repos/project/trunk
```

This changes only the URL in the metadata. It does not download files or verify that the new URL has the same repository history/path lineage. Only use it when the new URL represents the same logical content and revision history.

Explicitly declare a different base revision for the current local files:

```powershell
svn-lite set-revision --target E:\ExistingProject --revision 1350
```

This changes only metadata. It does not download or compare files. Use it only when you know the current directory corresponds exactly to that revision.

Then update to HEAD:

```powershell
svn-lite update --target E:\ExistingProject
```

Or update to a chosen revision:

```powershell
svn-lite update --target E:\ExistingProject --revision 1400
```

### Existing SVN working copy

V0.2.1 intentionally refuses `adopt` when the target contains `.svn`. To get a plain directory from a working copy, use `svn export` to a separate destination first, then adopt that exported directory. This prevents SVN metadata from remaining in the managed tree.

### Important migration note

If you change the URL to a different branch, repository, or unrelated path, the same numeric revision does not imply the same content lineage. In that situation, use `reset --url NEW_URL --revision N` instead of `set-url` followed by `update`.


## V0.2.2: automatically detect and migrate an existing SVN working copy

If you already have a normal SVN working copy, V0.2.2 can inspect it and convert it in place:

```powershell
svn-lite migrate-wc --target E:\OldSVNProject
```

The command automatically reads the working-copy root, repository URL, and base revision. It refuses migration unless:
- The target is the working-copy root (not a nested subdirectory).
- The working copy is at one uniform revision.
- Paths are not switched to a different URL.
- `svn status --xml --no-ignore` reports no local modifications, conflicts, unversioned files, or ignored files.

It exports from the local working copy into a sibling staging directory (so it does not re-download the whole project from the server), builds the manifest, then swaps the original working copy with the exported directory. The original is temporarily kept as `<target>.svn-lite-wc-backup` during the swap and removed after successful installation.

**Destructive conversion:** after success, the target is no longer an SVN working copy and `.svn` metadata is gone. Future operations must use SVN-Lite. Back up important working copies before migration.

If the working copy is dirty, first inspect it with `svn status`, then commit or revert changes and remove unversioned/ignored files. If you only want to create an SVN-Lite snapshot while keeping the original working copy, use `svn export E:\OldSVNProject E:\OldSVNProject-export` and then `svn-lite adopt` on the export with the detected URL/revision.

The migration checks uniform base revisions and rejects switched/external URLs. Repositories using complex `svn:externals` should be tested separately; this version does not promise recursive external management.


## V0.2.3: large-directory fast adoption

For large trees, `adopt` is metadata-only: it writes the repository URL and declared revision without recursively walking the directory or hashing files. This makes adoption independent of whether the directory contains ten files or one million files (apart from filesystem metadata access to the root).

The manifest now has an `inventory` field:
- `none`: revision-only mode; no full file baseline is stored. `update` only processes SVN paths changed since the declared revision and does not hash the whole local tree afterward.
- `full`: a full SHA-256 file inventory exists and `verify` can compare files against it.

In `inventory=none` mode, `verify` intentionally reports that a full baseline is unavailable instead of silently claiming success or scanning hundreds of GB. This is expected behavior, not an error in adoption. A future opt-in `index` command can build a full inventory with progress reporting when desired.

Checkout and reset also write revision-only metadata, avoiding a second full read of all downloaded files. The migration command still has to materialize an export of a working copy and can therefore require substantial extra disk space and I/O.


## V0.3.0: SQLite file index and explicit full scans

SVN-Lite now uses `.svn-lite.db` (SQLite) for the optional file verification index. The database contains:
- `metadata`: repository URL, declared revision, inventory mode, schema version and index timestamp.
- `files`: relative path, size, modification time, SHA-256 and file mode.

`adopt`, `checkout`, and ordinary `update` do not recursively hash the tree. They maintain revision metadata only. An update invalidates an existing full file index rather than doing an implicit full rescan; run `index` again when you explicitly want a new baseline.

Build now requires downloading the Go dependency `modernc.org/sqlite` ([pkg.go.dev](https://pkg.go.dev/modernc.org/sqlite)) once:

```powershell
go mod tidy
go build -o svn-lite.exe ./cmd/svn-lite
```

Explicit full indexing (reads every regular file and calculates SHA-256):

```powershell
svn-lite.exe index --target E:\MyProject --workers 8 --progress-every 2s
```

Explicit full verification (reads and hashes every regular file and compares it with SQLite):

```powershell
svn-lite.exe verify --target E:\MyProject --workers 8 --progress-every 2s
```

`index` is transactional: the old SQLite file index remains in place until the new scan succeeds and commits. It uses a bounded worker queue, so it does not keep one million file records in memory. Progress is reported by files completed and elapsed time. On a multi-hundred-GB tree, full indexing/verification can still take a long time and generate substantial disk I/O; it is opt-in only.

After an SVN update, the current SQLite file inventory is marked `none`, because changed paths may invalidate the previous baseline. Revision metadata remains current. Run `index` again to rebuild the complete verification baseline.

SQLite is used as a local metadata/index database; it is not an SVN working-copy database and does not store file contents or historical versions.


### Recommended workflow for very large projects

```powershell
# Fast metadata-only adoption; does not scan the tree
svn-lite.exe adopt --target E:\MyProject --url https://svn.example.com/project --revision 1500

# Ordinary incremental sync; only changed paths are fetched
svn-lite.exe update --target E:\MyProject

# Only when you explicitly want a full SHA-256 baseline:
svn-lite.exe index --target E:\MyProject --workers 8 --progress-every 5s

# Only when you explicitly want a full integrity audit:
svn-lite.exe verify --target E:\MyProject --workers 8 --progress-every 5s
```

The SQLite index is stored in `.svn-lite.db`. The file index is invalidated after an update that changes paths, so a later full verification requires an explicit re-index. If an update has no file changes, the existing file index remains valid and only the revision metadata is advanced.


## SQLite driver setup and build troubleshooting

SQLite driver documentation: https://pkg.go.dev/modernc.org/sqlite

The source imports the driver with:

```go
import _ "modernc.org/sqlite"
```

The pinned dependency is `modernc.org/sqlite v1.34.5` in `go.mod`. Do not replace it with the pkg.go.dev URL; pkg.go.dev is documentation, while Go downloads the module through a Go module proxy.

### Build on a machine with access to the Go module proxy

```powershell
cd E:\SVN-Lite
go env -w GOPROXY=https://proxy.golang.org,direct
go mod download
go mod tidy
go test ./...
go build -o svn-lite.exe ./cmd/svn-lite
```

If `proxy.golang.org` is unreachable in your network, try a reachable proxy, for example:

```powershell
go env -w GOPROXY=https://goproxy.cn,direct
go mod download
go mod tidy
```

If the build machine is offline, run `go mod download` on a connected machine with the same Go version and OS-independent module requirements, then transfer the populated Go module cache (or use an internal Go module proxy) to the offline machine. `go mod tidy` cannot succeed without the module source and its transitive dependencies.

### Verify dependency resolution

```powershell
go list -m all
go list -f "{{.Dir}}" modernc.org/sqlite
```

The second command should print the local module-cache directory for `modernc.org/sqlite`.

If `go mod tidy` still fails, capture the complete output of:

```powershell
go version
go env GOPROXY GOSUMDB GOPATH
go mod tidy -v
```

Do not remove the SQLite dependency: `.svn-lite.db` requires a functioning SQLite driver.


## V0.3.2: update progress and diagnostics

`update` now accepts explicit progress options:

```powershell
svn-lite.exe update --target E:\MyProject --verbose --progress-every 5s --workers 8
```

- `--verbose` prints phase transitions and periodic progress.
- `--debug` is an alias for verbose diagnostic progress output (no separate debug build is required).
- `--progress-every` controls heartbeat interval, e.g. `2s`, `5s`, `30s`.
- `--workers` controls concurrent file downloads.

The output identifies manifest loading, remote HEAD lookup, SVN diff/change detection, parsed changed-path count, downloads, filesystem transaction application, and metadata commit. SVN diff XML is parsed as a stream, so the complete XML response is no longer buffered and unmarshaled as one giant document. The resulting changed-path list is still held in memory; for extraordinarily large change sets a future version should spool it into SQLite.

Example:

```text
[0s] update started: target=E:\MyProject
[0s] loading local manifest
[0s] local state: revision=1500 inventory=none
[0s] querying remote HEAD: https://svn.example.com/project
[2s] querying SVN changes: r1500:r1850 (this can take time on large ranges)
[7s] SVN diff parsed 1200 changed paths so far
[12s] SVN diff parsed 5400 changed paths so far
[13s] SVN change detection complete: 5500 raw paths
[13s] download phase starting
[18s] download progress: 100/5200 files completed
[23s] download progress: 300/5200 files completed
[...]
[... ] apply progress: 100/...
[... ] update committed successfully
```


### Diagnose a seemingly stalled update

Use verbose mode and a short heartbeat interval:

```powershell
svn-lite.exe update --target E:\MyProject --verbose --progress-every 3s --workers 4
```

`--debug` is an alias for `--verbose`. The command prints elapsed time and phase-specific heartbeats. During the SVN diff phase, it reports how many changed paths have been parsed. During download it reports completed file count. During transaction preparation/application it reports path counts.

If output remains at `querying remote HEAD`, the delay is in the SVN `info` request/network/authentication. If it remains at `querying SVN changes`, SVN is still producing the summarize XML or parsing a large change set. If it remains at `preparing download plan`, the local program is collapsing/building the work queue. If it remains at `download progress`, check SVN server throughput and the selected worker count.

## V0.3.2 release note

This release adds runtime diagnostics to `update`; it does not change the SQLite driver version. No debug-only rebuild is required. Use `--debug` or `--verbose` at runtime.

Recommended diagnostic command for a large repository:

```powershell
svn-lite.exe update --target E:\MyProject --debug --progress-every 3s --workers 4
```

The progress display is phase-oriented. It does not claim an exact percentage when SVN itself has not exposed a total count yet. The SVN summarize XML is streamed and periodic parsed-path counts are shown while the command is running.


## V0.3.3: SQLite-backed streaming update pipeline

For repositories where large updates are normal, the update pipeline now:

1. Streams each `<path>` entry from `svn diff --summarize --xml` directly into a staging SQLite `pending_changes` table.
2. Keeps only a bounded worker queue in memory while downloading changed files.
3. Collapses child entries covered by added/replaced/deleted directories in SQL.
4. Applies changes in batches of 500 paths, using keyset pagination instead of loading the complete operation list.
5. Writes rollback intent rows to a SQLite `txn_entries` table before each batch is applied. A small JSON header points recovery to the staging database.

This avoids building million-element Go slices and million-entry JSON transaction journals. The temporary staging directory (including its SQLite database, downloaded files and backups) can still become large; it is removed after commit or recovery. Ensure sufficient free disk space for changed file contents and backups.

Use `update --debug --progress-every 5s --workers 4` to observe diff parsing, queued paths, download counts and apply counts. The SVN diff heartbeat also reports that the subprocess is still running when it has not emitted a path yet.


## V0.3.3 implementation details

The update path is SQLite-backed end to end for large change sets. It does not build a `[]Change` or `[]applyOp` for normal `update`; the legacy slice-based helper remains only for older internal paths/tests. The stage SQLite DB holds `pending_changes` and `txn_entries`. The in-memory download queue is bounded to a small multiple of worker count, and apply uses 500-row keyset pages.

If a process is interrupted after filesystem application starts, `.svn-lite-active-txn.json` with journal version 2 points to the staging directory. Recovery streams the SQLite rollback entries in reverse order and restores the prior manifest. Keep the `.svn-lite-tmp-*` staging directory until recovery has completed; do not manually delete it while a transaction journal exists.


### Progress phases

With `--debug`, the update emits heartbeat messages even when SVN has not yet produced the first XML path. Once paths begin arriving, it reports parsed/stored path counts. SQLite then calculates effective operations (directory changes subsume their descendants), downloads through a bounded worker queue, and applies filesystem changes in 500-path batches. The SQL partial index `idx_pending_directory_ops` is used to accelerate directory-descendant collapsing for large change sets.


### Suggested settings for very large, frequently updated repositories

Start conservatively to avoid saturating the SVN server or local storage:

```powershell
svn-lite.exe update --target E:\MyProject --debug --progress-every 5s --workers 4
```

After observing server load and local disk latency, increase `--workers` gradually (for example 8 or 12). The worker queue is bounded; changed paths and transaction records are stored in the staging SQLite database rather than giant in-memory slices.


If SVN-Lite is forcibly terminated during diff generation or download (before the filesystem transaction begins), no target files have been modified, but an abandoned `.svn-lite-tmp-*` staging directory may remain. It can be removed manually after confirming no SVN-Lite process is running and no `.svn-lite-active-txn.json` journal refers to it. The tool deliberately avoids enumerating the project root automatically, because a project may have millions of entries directly under that directory.


## V0.3.4: batched SVN client updates (default)

The default update download mode now uses a **sparse temporary SVN working copy** instead of starting one `svn cat` process per file:

1. Create one temporary working copy at the requested revision with `--depth empty`.
2. Stream changed paths from SQLite in bounded batches (maximum 250 paths and approximately 24 KB of path arguments per invocation).
3. Run one `svn update --parents --depth infinity -r REV path...` per batch. SVN can reuse a single client process/session for many paths and apply its native delta transfer.
4. Copy the updated entries into the staging area, then use the existing SQLite-backed transactional apply process.

This mode is intended for update runs where many files change. It reduces process startup and repeated client initialization substantially; actual network protocol efficiency still depends on the SVN server and repository access method.

Usage:

```powershell
svn-lite.exe update --target E:\MyProject --download-mode batch --debug --progress-every 5s
```

The previous per-file `svn cat` implementation remains available as a fallback:

```powershell
svn-lite.exe update --target E:\MyProject --download-mode per-file --workers 4 --debug
```

Batch mode uses a temporary `.svn` working copy only inside `.svn-lite-tmp-*`; it is removed after a successful update. It is not placed in the managed project tree. If interrupted, SVN-Lite's transaction recovery restores the target files; stale staging directories may be removed only after confirming no SVN-Lite process is running and no active transaction journal refers to them.

Batch mode currently rejects SVN symlink/special filesystem entries when copying staged content. Repositories relying on `svn:special`, `svn:externals`, switched subtrees, or unusual file properties should be tested before production use.


## V0.3.5: single-process batched SVN update

The default `batch` download mode now creates one sparse temporary working copy and writes the changed relative paths to a UTF-8 `svn-targets.txt` file. It invokes one `svn update --targets` command for the entire update, rather than one `svn cat` per file or a process per small batch. SVN updates the sparse working copy using its native client protocol and file deltas. SVN-Lite then streams the SQLite change list again and copies updated files/directories into the transaction staging area.

Example:

```powershell
svn-lite.exe update --target E:\MyProject --download-mode batch --debug --progress-every 5s
```

The update log reports sparse checkout, targets-file generation, SVN update heartbeat/output lines, staging progress, and transactional apply progress. `--workers` only applies to `--download-mode per-file`; batch mode is driven by one SVN process.

Fallback mode remains available:

```powershell
svn-lite.exe update --target E:\MyProject --download-mode per-file --workers 4 --debug
```

Batch mode passes changed targets through SVN's `--targets` option, avoiding Windows command-line length limits and per-file process startup. It intentionally uses `--ignore-externals`; external working copies are not synchronized. It rejects path names containing newline characters because those cannot be represented safely in a line-oriented targets file. Symlink/special entries are not supported by the current staging copier.


### V0.3.5 staging I/O optimization

After the single batched `svn update` finishes, SVN-Lite moves updated entries from the sparse working copy into the transaction download area using same-filesystem renames. It does not copy file bytes a second time. This reduces local disk I/O and temporary disk-space pressure for large updates.


## V0.3.6: resumable Diff checkpoints without a temporary SVN working copy

V0.3.6 deliberately removes the sparse temporary SVN working-copy download mode. It does not clone or export the 500 GB project into a second working tree.

For an update from rA to rB, SVN-Lite creates a deterministic staging directory containing only the changed payloads that are being downloaded. The base/target revisions and the staging directory name are recorded in the main `.svn-lite.db`.

### Diff recovery

- `pending_changes` is stored in the persistent session database.
- Diff rows are committed every 250 paths.
- If SVN closes the XML stream unexpectedly, the current incomplete SQLite transaction is rolled back while previous checkpoints remain.
- SVN-Lite retries the same rA:rB Diff from the beginning (default 3 additional retries).
- Paths are UPSERTed by their repository-relative path, so replay is idempotent and already-staged download states are preserved.
- A completed Diff is marked `diff_complete`; later invocations skip Diff entirely and continue downloads.

SVN's `diff --summarize` has no general path cursor, so the tool cannot resume the server stream at path 2,900. It replays the same revision range and reuses the already committed SQLite rows. This avoids losing progress and avoids starting over at the file-download phase, though the server still has to resend the Diff listing.

### Download and apply recovery

- Changed files are fetched directly with `svn cat` into per-file `.part` files under the session staging directory; added/replaced directories use `svn export` for that changed directory only.
- A file is marked `STAGED` only after its download completes and the `.part` file is atomically renamed.
- On restart, `STAGED` files are skipped; only missing/pending payloads are downloaded.
- The transaction recovery path restores the old target files and moves new payloads back into the session staging directory, preserving the Diff and downloads for replay.
- No full repository copy or temporary SVN working copy is created. Temporary disk usage is proportional to the changed payloads and rollback data, not the unchanged 500 GB tree.

Run:

```powershell
svn-lite.exe update --target E:\MyProject --debug --progress-every 5s --workers 4 --diff-retries 3 --retry-delay 5s
```

If an update session is interrupted, run the same command again. If you explicitly want to abandon it:

```powershell
svn-lite.exe discard-session --target E:\MyProject
```

Do not discard a session unless you intentionally want to delete its staged changed files and start that revision range again. If `HEAD` advances while a session is incomplete, a plain `update` resumes the saved target revision first; run `update` again afterward to catch up to the newer HEAD.

### Binary files

This no-working-copy mode currently downloads changed files as complete contents using `svn cat`; SVN-Lite does not apply binary deltas to plain files. Binary delta reconstruction is intentionally deferred. This is a deliberate trade-off to avoid a full temporary working copy and preserve simple file-level retry semantics.


### Checkpoint prefetch

With `--prefetch=true`, each full checkpoint of 250 paths becomes available to the downloader before the listing completes. The complete change plan is still required before applying changes, because a later directory operation may cover earlier child entries. Prefetch is disabled by default.

Disable checkpoint prefetch if it overloads an unstable SVN server:

```powershell
svn-lite.exe update --target E:\MyProject --debug --prefetch=false
```


### Bounded disk usage during apply

With the default `--prefetch=false`, after Diff completes SVN-Lite downloads and applies at most 500 effective paths per batch. Each batch is committed before the next batch is fetched. Existing target files are moved to a same-filesystem backup directory (rename, not a second copy); after the batch is durably marked `APPLIED`, its backup is removed. Therefore staging payload is normally bounded by one batch rather than all changed files.

If the process stops during a batch, recovery rolls back only that in-progress batch and moves its new payloads back to staging. Previously committed batches remain marked `APPLIED` and are skipped on resume. The overall Revision is advanced only after every batch is complete.

A single added/replaced directory is exported as one subtree and can itself be large. `--prefetch=true` is optional and can stage payloads before Diff completes; it is disabled by default to conserve disk space.

`discard-session` is refused after any paths have been marked `APPLIED`, because deleting the session would leave the project at a mixed revision. In that case, resume the same update target until it completes.


## V0.3.6 operational notes

The V0.3.5 sparse temporary working-copy batch mode has been removed from `update`. V0.3.6 intentionally updates the managed directory directly and stages only changed payloads. The default update path never performs `svn checkout` and never creates a temporary working copy.

The default `--prefetch=false` mode waits until the Diff listing is complete, then downloads/applies up to 500 effective paths per batch. This bounds staging disk use to one batch in normal operation. The `--prefetch=true` option overlaps downloads with Diff listing but may accumulate more staged changed payloads, so leave it disabled when conserving disk space is the priority.


## V0.3.7: reliable SVN Diff stream and transient retry

V0.3.7 fixes the Diff XML EOF handling:

- The XML parser no longer immediately kills `svn` when it sees an unexpected EOF.
- SVN stdout and stderr are drained independently. The process is waited for, and its exit code and complete stderr are collected before the error is reported.
- Errors are classified. Unexpected/truncated XML, connection resets/timeouts, common transient SVN RA errors (`E175002`, `E175003`, `E170013`, `E120108`) and HTTP 502/503/504 are retryable. Authentication/authorization and missing repository/path errors are not retried.
- Diff rows continue to be committed to SQLite every 250 parsed paths. A failed attempt rolls back only its current uncommitted batch; previously committed paths remain.
- A retry replays the same base/target revision range and UPSERTs by path. Existing `STAGED`/`APPLIED` states are preserved unless the change kind/item for that path actually changed.
- Retry delay uses exponential backoff, capped at 60 seconds. The CLI default is 10 additional Diff retries.

Run:

```powershell
svn-lite.exe update --target E:\MyProject --debug --progress-every 5s --diff-retries 10 --retry-delay 5s
```

Backoff sequence with the default delay: 5s, 10s, 20s, 40s, 60s, then 60s for further retries.

A failed Diff session remains associated with its original base and target revisions. Run the same `update` command again to resume that session. If a session is active, an update without `--revision` resumes its saved target revision first; it does not silently change the target to a newer HEAD.

The error now includes:
- number of paths parsed in the failed attempt;
- SVN process exit code;
- SVN stderr;
- XML parser error, if any;
- whether SVN-Lite classified the failure as retryable.

This change does not solve server-side instability, but it avoids treating a truncated stream as a local XML-buffer problem and makes transient failures recoverable without discarding committed Diff checkpoints.
