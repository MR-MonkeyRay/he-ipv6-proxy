// Package version exposes build and release version metadata for he-ipv6-proxy.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

var (
	version   = "v0.1.0"
	gitCommit = "unknown"
	buildTime = "unknown"
)

// Info describes the running binary's version and build provenance.
type Info struct {
	Version   string
	GitCommit string
	BuildTime string
	GoVersion string
	Platform  string
}

// Current returns the build metadata populated via -ldflags -X or VCS build info.
func Current() Info {
	ver := strings.TrimSpace(version)
	if ver == "" {
		ver = "dev"
	} else if ver != "dev" && !strings.HasPrefix(ver, "v") {
		ver = "v" + ver
	}
	commit := strings.TrimSpace(gitCommit)
	built := strings.TrimSpace(buildTime)

	if bi, ok := debug.ReadBuildInfo(); ok {
		if (ver == "" || ver == "dev") && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			ver = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if (commit == "" || commit == "unknown") && s.Value != "" {
					commit = s.Value
					if len(commit) > 12 {
						commit = commit[:12]
					}
				}
			case "vcs.time":
				if (built == "" || built == "unknown") && s.Value != "" {
					built = s.Value
				}
			}
		}
	}
	if commit == "" {
		commit = "unknown"
	}
	if built == "" {
		built = "unknown"
	}

	return Info{
		Version:   ver,
		GitCommit: commit,
		BuildTime: built,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
}

// String formats Info as a single-line human-readable version banner.
func (i Info) String() string {
	return fmt.Sprintf("he-ipv6-proxy %s (commit=%s, built=%s, go=%s, platform=%s)",
		i.Version, i.GitCommit, i.BuildTime, i.GoVersion, i.Platform)
}
