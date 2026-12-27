// Package buildinfo says which build of gitdb is running, for AdminService.GetVersion.
package buildinfo

import "runtime/debug"

// Version is the release, set at build time with
// -ldflags "-X github.com/hyperspike/gitdb/internal/buildinfo.Version=v1.2.3"; otherwise the
// module's version, which is "(devel)" for a build from a checkout.
var Version = ""

// Get returns the version and the VCS revision the binary was built from ("" when unknown).
func Get() (version, revision string) {
	version = Version
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return version, ""
	}
	if version == "" {
		version = bi.Main.Version
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			revision = s.Value
		}
	}
	return version, revision
}
