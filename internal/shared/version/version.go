// Package version holds the build version, dd-mm-yy.nn (nn = build number of
// that day). Builds set it with:
//
//	-ldflags "-X go-clouddrive/internal/shared/version.Version=18-12-26.01"
package version

var Version = "dev"
