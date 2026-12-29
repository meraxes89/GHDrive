package cli

import (
	"fmt"
	"runtime"

	"github.com/spf13/cobra"
)

// Build metadata injected at link time via -ldflags "-X ...".
var (
	buildVersion = "0.1.0-dev"
	buildCommit  = "dev"
	buildDate    = "unknown"
)

// VersionInfo describes the compiled binary.
type VersionInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Go      string `json:"go"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

// BuildInfo returns an immutable snapshot of build metadata.
func BuildInfo() VersionInfo {
	return VersionInfo{
		Version: buildVersion,
		Commit:  buildCommit,
		Date:    buildDate,
		Go:      runtime.Version(),
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}
}

func newVersionCmd(rc *rootContext) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version and build metadata",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			info := BuildInfo()
			if rc.gf.jsonOut {
				return writeJSON(rc.streams.Out, info)
			}
			_, err := fmt.Fprintf(rc.streams.Out, "ghdrive %s (%s, %s) %s %s/%s\n",
				info.Version, info.Commit, info.Date, info.Go, info.OS, info.Arch)
			return err
		},
	}
}
