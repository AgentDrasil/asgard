// Package version exposes the build version of the asgard binaries.
package version

import (
	"runtime/debug"
	"time"
)

const (
	defaultVersion = "dev"
	shortRevLen    = 8
	timeFormat     = "2006-01-02-15-04-05"
)

// Version overrides the build version when set at link time with
// -ldflags "-X github.com/AgentDrasil/asgard/pkg/version.Version=...".
// When unset (or left at "dev"), Get derives the version from Go's embedded
// VCS build info ("<UTC commit time>:<short commit>", e.g.
// "2026-01-02-15-23-30:abc123ed"), falling back to "dev" when unavailable.
var Version = defaultVersion

// Get returns the build version.
func Get() string {
	if Version != "" && Version != defaultVersion {
		return Version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return defaultVersion
	}
	return fromBuildInfo(info)
}

func fromBuildInfo(info *debug.BuildInfo) string {
	if info == nil {
		return defaultVersion
	}
	var rev, vcsTime string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.time":
			vcsTime = s.Value
		}
	}
	if rev == "" {
		return defaultVersion
	}
	if len(rev) > shortRevLen {
		rev = rev[:shortRevLen]
	}
	if vcsTime != "" {
		if t, err := time.Parse(time.RFC3339, vcsTime); err == nil {
			return t.UTC().Format(timeFormat) + ":" + rev
		}
	}
	return rev
}
