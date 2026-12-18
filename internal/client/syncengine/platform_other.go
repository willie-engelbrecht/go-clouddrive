//go:build !windows

package syncengine

import "io/fs"

// isFile reports whether a non-directory is a file to sync.
func isFile(m fs.FileMode) bool { return m.IsRegular() }

func isSharingViolation(error) bool { return false }

// hideFile is a no-op: the scratch folder name starts with a dot.
func hideFile(string) {}
