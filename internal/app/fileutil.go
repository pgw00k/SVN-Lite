package app

import "os"

// replaceFile atomically replaces dst with src on supported local filesystems.
// Both paths are kept in the same checkout directory/filesystem.
func replaceFile(src, dst string) error { return os.Rename(src, dst) }
