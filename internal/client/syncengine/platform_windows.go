package syncengine

import (
	"errors"
	"io/fs"
	"syscall"

	"golang.org/x/sys/windows"
)

// isFile reports whether a non-directory is a file to sync. Synced files
// become Cloud Files placeholders (see package cloudfiles), which carry a
// reparse point that Go reports as ModeIrregular; they are ordinary files.
// Symlinks, devices and the like are not synced.
func isFile(m fs.FileMode) bool {
	t := m.Type()
	return t == 0 || t == fs.ModeIrregular
}

// isSharingViolation reports that another process holds the file open
// exclusively (for example Explorer while it is still copying it).
func isSharingViolation(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == windows.ERROR_SHARING_VIOLATION || errno == windows.ERROR_LOCK_VIOLATION)
}

// hideFile sets the hidden attribute so the scratch folder does not clutter
// Explorer.
func hideFile(path string) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_HIDDEN != 0 {
		return
	}
	windows.SetFileAttributes(p, attrs|windows.FILE_ATTRIBUTE_HIDDEN)
}
