//go:build !windows

package syncengine

func isSharingViolation(error) bool { return false }

// hideFile is a no-op: the scratch folder name starts with a dot.
func hideFile(string) {}
