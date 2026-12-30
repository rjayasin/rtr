// Command rtr is a terminal UI for browsing bookmarked remote SSH hosts and
// transferring files/directories between the remote and local machine via
// rsync — pulling them down or pushing them up — with live progress. See
// README.md for details.
//
// Usage:
//
//	rtr                  launch the TUI
//	rtr config           open the config file in $EDITOR
//	rtr update           update rtr to the latest release
//	rtr version          print the version
//	rtr --config-path    print the config file path
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/ui"
	"github.com/rjayasin/rtr/internal/update"
)

// version is the build version, overridden via -ldflags "-X main.version=...".
// It stays "dev" for plain `go build`/`go run` source builds.
var version = "dev"

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run carries out the command line and returns the exit status. opts reach the
// TUI.
func run(args []string, stdout, stderr io.Writer, opts ...tea.ProgramOption) int {
	var err error
	switch {
	case len(args) > 0 && args[0] == "config":
		err = runConfig()
	case len(args) > 0 && args[0] == "update":
		err = runUpdate(stdout)
	case len(args) > 0 && slices.Contains([]string{"version", "--version", "-v"}, args[0]):
		fmt.Fprintf(stdout, "rtr %s\n", version)
	default:
		return runTUI(args, stdout, stderr, opts...)
	}
	return report(err, stderr)
}

// report prints err, if any, and returns the exit status it calls for.
func report(err error, stderr io.Writer) int {
	if err != nil {
		fmt.Fprintln(stderr, "rtr:", err)
		return 1
	}
	return 0
}

// applyUpdate is a variable so tests can stay offline.
var applyUpdate = update.Apply

// runUpdate implements `rtr update`: fetch the latest release and replace the
// running binary in place if it is newer, printing progress as it goes.
func runUpdate(stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	fmt.Fprintf(stdout, "rtr %s — checking for updates…\n", version)
	v, updated, err := applyUpdate(ctx, version, func(msg string) {
		fmt.Fprintf(stdout, "  • %s\n", msg)
	})
	if err != nil {
		return err
	}
	if !updated {
		fmt.Fprintf(stdout, "Already up to date (%s).\n", v)
		return nil
	}
	fmt.Fprintf(stdout, "✓ Updated %s → %s. Restart rtr to use the new version.\n", version, v)
	return nil
}

func runTUI(args []string, stdout, stderr io.Writer, opts ...tea.ProgramOption) int {
	fs := flag.NewFlagSet("rtr", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showPath := fs.Bool("config-path", false, "print the config file path and exit")
	fs.Usage = func() {
		fmt.Fprint(stderr,
			"Usage:\n"+
				"  rtr [flags]   launch the TUI\n"+
				"  rtr config    open the config file in $EDITOR\n"+
				"  rtr update    update rtr to the latest release\n"+
				"  rtr version   print the version\n\n"+
				"Flags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2 // fs has printed it
	}

	if *showPath {
		dp, err := config.DefaultPath()
		if err == nil {
			fmt.Fprintln(stdout, dp)
		}
		return report(err, stderr)
	}
	cfg, err := config.Load("")
	if err == nil {
		err = ui.Run(cfg, version, opts...)
	}
	return report(err, stderr)
}

// runConfig implements `rtr config`: ensure the config file exists (creating it
// with defaults if needed), then open it in the user's editor.
func runConfig() error {
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	return openInEditor(cfg.Path())
}

// editorCommand returns the editor argv, honoring $EDITOR, then $VISUAL, then vi.
// Multi-word values (e.g. "code -w") are split into command and arguments.
func editorCommand() []string {
	return strings.Fields(cmp.Or(
		strings.TrimSpace(os.Getenv("EDITOR")), strings.TrimSpace(os.Getenv("VISUAL")), "vi"))
}

func openInEditor(path string) error {
	argv := editorCommand()
	args := append(append([]string{}, argv[1:]...), path)
	cmd := exec.Command(argv[0], args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
