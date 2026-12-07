// Package version reports the Middlebird build version.
package version

import "runtime/debug"

// Version is set at build time with -ldflags "-X github.com/jannosiilbek/Middlebird/internal/version.Version=...".
var Version = ""

// String returns the build version, falling back to module build info.
func String() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
