// Package version carries build metadata injected at link time:
//
//	go build -ldflags "-X .../internal/version.Version=1.2.3 -X .../internal/version.Commit=abc123"
package version

// Build metadata. Defaults apply to local `go run` builds.
var (
	Version = "dev"
	Commit  = "none"
)
