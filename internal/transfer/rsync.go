// Package transfer runs rsync transfers (downloads and uploads) as detached
// processes that survive rtr exiting, parsing rsync's progress output (via a
// per-transfer log file) into a stream of events the UI can render and cancel.
package transfer

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/util"
)

// Job describes one rsync transfer between this machine and the bookmark's host.
// For a download (the default) Sources are remote paths copied into LocalDest on
// this machine; for an upload (Upload set) Sources are local paths copied into
// RemoteDest on the host.
type Job struct {
	Bookmark   config.Bookmark
	Sources    []string // absolute source paths (remote for download, local for upload)
	LocalDest  string   // download destination directory (local)
	RemoteDest string   // upload destination directory (remote)
	Upload     bool
	Cfg        config.RsyncConfig
}

// sshTransport builds the `ssh ...` string passed to rsync's -e option, carrying
// the bookmark's port, identity, and jump host. Returns "" when no non-default
// options are needed (rsync then uses its built-in ssh, honoring ~/.ssh/config).
func sshTransport(b config.Bookmark) string {
	parts := []string{"ssh"}
	if p := b.EffectivePort(); p != 22 {
		parts = append(parts, "-p", fmt.Sprintf("%d", p))
	}
	if b.Identity != "" {
		parts = append(parts, "-i", rshQuote(util.ExpandHome(b.Identity)))
	}
	if b.JumpHost != "" {
		parts = append(parts, "-J", rshQuote(b.JumpHost))
	}
	if len(parts) == 1 {
		return ""
	}
	return strings.Join(parts, " ")
}

// rshQuote quotes one word of rsync's -e value. rsync splits that value itself:
// on spaces, honoring quotes, with a doubled quote standing for a literal one.
func rshQuote(s string) string {
	if !strings.ContainsAny(s, ` '"`) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// remoteSpec is the user@host:path argument naming p on the bookmark's host. An
// IPv6 literal is bracketed so rsync doesn't split it at its first colon.
func remoteSpec(b config.Bookmark, p string) string {
	host := b.SSHHost()
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	if b.User != "" {
		host = b.User + "@" + host
	}
	return host + ":" + p
}

// PartialDir is where rsync keeps an interrupted file, relative to that file's
// destination directory. Plain --partial would instead leave it under the real
// name, replacing an existing complete file with a truncated one. rsync resumes
// from this directory and removes it once the file completes.
const PartialDir = ".rtr-partial"

// usePartialDir reports whether args keep partial files without saying where.
// --inplace and --append write to the real file and reject --partial-dir.
func usePartialDir(args []string) bool {
	partial := false
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--partial-dir"), a == "--inplace", strings.HasPrefix(a, "--append"):
			return false
		case a == "--partial", shortFlags.MatchString(a) && strings.Contains(a, "P"):
			partial = true
		case a == "--no-partial":
			partial = false
		}
	}
	return partial
}

// shortFlags matches bundled one-letter options such as "-avP".
var shortFlags = regexp.MustCompile(`^-[A-Za-z]+$`)

// BuildArgs assembles the full rsync argument vector (excluding the binary name).
// Base flags come from config; rtr always appends --info=progress2 (machine
// readable overall progress) and --no-inc-recursive (so rsync sizes the whole
// transfer up front, making the percentage meaningful).
func BuildArgs(j Job) []string {
	flags := j.Cfg.Flags
	if len(flags) == 0 {
		flags = []string{"-a", "-z", "--partial", "--human-readable"}
	}
	args := make([]string, 0, len(flags)+len(j.Cfg.ExtraArgs)+len(j.Sources)+5)
	args = append(args, flags...)
	// --info=progress2 drives the progress bar; --no-inc-recursive sizes the
	// whole transfer up front so the percentage is meaningful; -s/--secluded-args
	// transmits remote paths to the remote rsync without a remote shell parsing
	// them, so spaces and special characters need no quoting. rtr execs rsync
	// directly (no local shell), so the source paths below are passed verbatim.
	args = append(args, "--info=progress2", "--no-inc-recursive", "-s")
	if usePartialDir(append(append([]string{}, flags...), j.Cfg.ExtraArgs...)) {
		args = append(args, "--partial-dir="+PartialDir)
	}
	args = append(args, j.Cfg.ExtraArgs...)

	if t := sshTransport(j.Bookmark); t != "" {
		args = append(args, "-e", t)
	}
	if j.Upload {
		// Local sources copied up into the remote destination directory.
		args = append(args, j.Sources...)
		args = append(args, remoteSpec(j.Bookmark, j.RemoteDest))
		return args
	}
	for _, src := range j.Sources {
		args = append(args, remoteSpec(j.Bookmark, src))
	}
	args = append(args, j.LocalDest)
	return args
}

// Event is one update emitted while rsync runs. Exactly one field group is set:
// a Progress sample, a raw output Line, or the terminal Done (with optional Err).
type Event struct {
	Progress *Progress
	Line     string
	Done     bool
	Err      error
}

// PreviewCommand returns a human-readable approximation of the command rtr will
// run, for display in the UI before a transfer starts.
func (j Job) PreviewCommand() string {
	bin := j.Cfg.Binary
	if bin == "" {
		bin = "rsync"
	}
	return bin + " " + strings.Join(BuildArgs(j), " ")
}
