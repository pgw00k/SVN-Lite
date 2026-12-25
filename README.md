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
