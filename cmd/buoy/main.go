package main

import (
	"context"
	"os"

	"charm.land/fang/v2"
	"github.com/spf13/cobra"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

func newRootCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "buoy",
		Short:         "Track container image versions",
		Long:          "buoy tracks container image versions and reports available updates.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
}

func main() {
	if err := fang.Execute(context.Background(), newRootCmd(), fang.WithVersion(version)); err != nil {
		os.Exit(1)
	}
}
