# Changelog

## 0.3.3

- Normal `update` streams SVN summarize XML paths directly into a staging SQLite database.
- Removed the million-entry in-memory change list from the normal update path.
- Uses a bounded download worker queue; staged file downloads are kept on disk.
- Applies filesystem changes in 500-path batches using SQLite keyset pagination.
- Stores rollback intent in a staging SQLite table and uses a small version-2 transaction journal header for crash recovery.
- Adds a partial SQLite index for directory operations so added/replaced/deleted directory changes can subsume descendants efficiently.
- Adds progress logs for SVN diff heartbeat, parsed/stored path counts, effective change count, download progress, batch journal commits, and filesystem apply progress.
- SVN export stdout is discarded to avoid buffering one line per exported file in memory.
