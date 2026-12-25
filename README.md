# SVN-Lite

**Version: V0.2 (reliability update)**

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
svn-lite info --target ./project
svn-lite remote-info --url https://svn.example.com/repos/project
svn-lite verify --target ./project
svn-lite changes --url https://svn.example.com/repos/project --from 1000 --to 1200
svn-lite reset --url https://svn.example.com/repos/project --revision 1500 --target ./project
```

The target directory must not already contain unrelated data for `checkout` or `reset`.
`update` overwrites locally modified files because this tool is designed for read-only deployment directories.

## Important behavior and limitations

- `checkout` uses `svn export`; no `.svn` metadata is created.
- `update` gets a summarized change list and downloads the target revision's complete contents for changed files.
- Directories added/replaced are exported recursively. Deleted paths are removed.
- A manifest (`.svn-lite.json`) records the repository URL, revision, and SHA-256/size for regular files.
- Downloads are staged and run with up to 8 workers.
- Updates are serialized with a lock file beside the target directory.
- Before applying changes, SVN-Lite writes a transaction journal and copies the old manifest. On the next `update`, `verify`, or `info`, an interrupted transaction is rolled back before continuing.
- Files are replaced from same-volume staging paths; manifest replacement is performed after all file operations succeed.
- This protects against ordinary process termination and many interruption points. It is not a substitute for filesystem-level durability guarantees (for example sudden power loss or storage-controller write-cache loss).
- `verify` checks the current manifest against local files and reports missing, changed, and unexpected files. It does not repair files.
- SVN externals are not recursively synchronized. The tool reports their presence only indirectly through SVN's export behavior; configure your repository accordingly.
- SVN properties such as executable bits and symlinks are not fully reproduced. A symlink in the exported tree causes manifest generation to fail rather than silently treating it as a regular file.
- A stale lock file may remain after a forced process kill. Confirm no SVN-Lite process is running, then remove `<target>.svn-lite.lock` before retrying.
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
