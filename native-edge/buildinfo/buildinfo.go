// Package buildinfo identifies one build of a client component. tools/build-client.ps1 stamps every
// binary of a build with the same Commit through -ldflags, so a client, a tray and a controller that
// were not built together can be told apart (and reported) at runtime.
package buildinfo

import "runtime/debug"

// Set by -ldflags "-X gamebond.local/nativeedge/buildinfo.Commit=...". Empty in a plain `go build`.
var (
	Commit = ""
	Built  = ""
)

// ID returns the stamped commit, or the VCS revision Go recorded, or "dev".
func ID() string {
	if Commit != "" {
		return Commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if len(rev) >= 8 {
			if dirty {
				return rev[:8] + "-dirty"
			}
			return rev[:8]
		}
	}
	return "dev"
}

// Map is the build record for status documents.
func Map(component string) map[string]string {
	m := map[string]string{"component": component, "commit": ID()}
	if Built != "" {
		m["built"] = Built
	}
	return m
}
