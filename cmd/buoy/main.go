package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/fang/v2"
	"github.com/spf13/cobra"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
	"github.com/mikelorant/buoy/internal/tui"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

type rootOptions struct {
	runtime     string
	icons       bool
	concurrency int
}

type cliDeps struct {
	detectRuntime func(ctx context.Context, preferred runtime.RuntimeKind) (runtime.Runtime, error)
	newChecker    func() tui.ImageChecker
	runTUI        func(ctx context.Context, opts tui.Options) error
	now           func() time.Time
}

func defaultDeps() cliDeps {
	return cliDeps{
		detectRuntime: func(ctx context.Context, preferred runtime.RuntimeKind) (runtime.Runtime, error) {
			return runtime.Detect(ctx, preferred, nil)
		},
		newChecker: func() tui.ImageChecker {
			return registry.NewChecker(nil)
		},
		runTUI: func(ctx context.Context, opts tui.Options) error {
			p := tea.NewProgram(tui.NewModel(ctx, opts))
			_, err := p.Run()
			return err
		},
		now: time.Now,
	}
}

func newRootCmd() *cobra.Command {
	return newRootCmdWithDeps(defaultDeps())
}

func newRootCmdWithDeps(deps cliDeps) *cobra.Command {
	opts := rootOptions{
		runtime:     string(runtime.KindAuto),
		icons:       true,
		concurrency: 6,
	}

	rootCmd := &cobra.Command{
		Use:           "buoy",
		Short:         "Track container image versions",
		Long:          "buoy tracks container image versions and pulls available updates.",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.concurrency < 1 {
				return fmt.Errorf("concurrency must be >= 1, got %d", opts.concurrency)
			}
			rt, err := deps.detectRuntime(cmd.Context(), runtime.RuntimeKind(opts.runtime))
			if err != nil {
				return err
			}
			return deps.runTUI(cmd.Context(), tui.Options{
				Runtime:     rt,
				Checker:     deps.newChecker(),
				Icons:       opts.icons,
				Concurrency: opts.concurrency,
				Now:         deps.now,
			})
		},
	}

	pf := rootCmd.PersistentFlags()
	pf.StringVar(&opts.runtime, "runtime", opts.runtime, "Container runtime to use (auto, docker, podman)")
	pf.BoolVar(&opts.icons, "icons", opts.icons, "Display Nerd Font status icons")
	pf.IntVar(&opts.concurrency, "concurrency", opts.concurrency, "Maximum concurrent registry checks")

	rootCmd.AddCommand(newCheckCmd(&opts, deps))

	return rootCmd
}

type jsonCheckOutput struct {
	Runtime string            `json:"runtime"`
	Results []jsonCheckResult `json:"results"`
}

type jsonCheckResult struct {
	Reference     string `json:"reference"`
	CurrentTag    string `json:"current_tag,omitempty"`
	LatestTag     string `json:"latest_tag,omitempty"`
	NewReference  string `json:"new_reference,omitempty"`
	CurrentDigest string `json:"current_digest,omitempty"`
	RemoteDigest  string `json:"remote_digest,omitempty"`
	Size          string `json:"size,omitempty"`
	Created       string `json:"created,omitempty"`
	Age           string `json:"age,omitempty"`
	Kind          string `json:"kind"`
	Updatable     bool   `json:"updatable"`
	Error         string `json:"error,omitempty"`
}

func buildCheckEntries(images []runtime.LocalImage, results []registry.CheckResult) []tui.CheckEntry {
	byRef := make(map[string][]runtime.LocalImage, len(images))
	for _, img := range images {
		byRef[img.Reference] = append(byRef[img.Reference], img)
	}

	entries := make([]tui.CheckEntry, len(results))
	for i, r := range results {
		var img runtime.LocalImage
		if q := byRef[r.Reference]; len(q) > 0 {
			img = q[0]
			byRef[r.Reference] = q[1:]
		} else if i < len(images) {
			img = images[i]
		}
		entries[i] = tui.CheckEntry{
			Image:  img,
			Result: r,
		}
	}
	return entries
}

func newCheckCmd(opts *rootOptions, deps cliDeps) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:           "check",
		Short:         "Check local images for updates",
		Long:          "Check local container images against remote registries without prompting to pull.",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.concurrency < 1 {
				return fmt.Errorf("concurrency must be >= 1, got %d", opts.concurrency)
			}
			rt, err := deps.detectRuntime(cmd.Context(), runtime.RuntimeKind(opts.runtime))
			if err != nil {
				return err
			}
			images, err := rt.ListImages(cmd.Context())
			if err != nil {
				return err
			}
			tui.SortImages(images)

			inputs := tui.ImagesToInputs(images)
			results := deps.newChecker().CheckAll(cmd.Context(), inputs, opts.concurrency, nil)
			entries := buildCheckEntries(images, results)
			tui.SortEntries(entries)

			nowFn := deps.now
			if nowFn == nil {
				nowFn = time.Now
			}
			now := nowFn()

			out := cmd.OutOrStdout()
			if asJSON {
				payload := jsonCheckOutput{
					Runtime: string(rt.Kind()),
					Results: make([]jsonCheckResult, len(entries)),
				}
				for i, entry := range entries {
					r := entry.Result
					item := jsonCheckResult{
						Reference:     r.Reference,
						CurrentTag:    r.CurrentTag,
						LatestTag:     r.LatestTag,
						NewReference:  r.NewReference,
						CurrentDigest: r.CurrentDigest,
						RemoteDigest:  r.RemoteDigest,
						Size:          entry.Image.Size,
						Created:       entry.Image.Created,
						Kind:          r.Kind.String(),
						Updatable:     tui.IsUpdatable(r.Kind),
					}
					if age := tui.FormatAge(entry.Image.Created, now); age != "-" {
						item.Age = age
					}
					if r.Err != nil {
						item.Error = r.Err.Error()
					}
					payload.Results[i] = item
				}
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(payload)
			}

			if len(entries) == 0 {
				_, err := fmt.Fprintln(out, "No tagged local images found.")
				return err
			}
			if deps.now != nil {
				_, err = fmt.Fprintln(out, tui.RenderTableAt(entries, opts.icons, now))
				return err
			}
			_, err = fmt.Fprintln(out, tui.RenderTable(entries, opts.icons))
			return err
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output check results as JSON")

	return cmd
}

func main() {
	if err := fang.Execute(context.Background(), newRootCmd(), fang.WithVersion(version)); err != nil {
		os.Exit(1)
	}
}
