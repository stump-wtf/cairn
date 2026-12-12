// Package clicmd builds the `cairn` command tree (SPEC-0008 "Command
// Surface and REST-Client Boundary"): the bare pipe/path ingest command,
// `add`, `read`, `comment`, `comments`, `login`, `logout`, and `whoami`. Every
// command funnels through internal/cliconfig for configuration resolution and
// internal/cliclient for the REST round trip and error decoding;
// cmd/cairn/main.go maps the returned error to a process exit code via
// internal/cliexit.
//
// This package carries no domain logic — it treats the server's response as
// authoritative (ADR-0003) — and it is deliberately thin. `login`/`logout`/
// `whoami` (cairn#21) authenticate against the ADR-0004 token seam: a
// bearer credential (a personal access token or a CAIRN_API_TOKENS entry),
// verified with a whoami round trip and stored via internal/cliconfig's OS-
// keyring-or-0600-file credential store. The OAuth 2.1 authorization-code +
// PKCE browser flow SPEC-0008 also describes is a later, separate issue
// (cairn#22 and on, SPEC-0007) that will layer onto the same command
// surface. `add` uploads as a single atomic request rather than the bounded
// concurrent uploader with per-file progress (cairn#22).
//
// Governing: SPEC-0008 (The cairn Command-Line Interface), ADR-0003 (Triple
// Surface Parity), ADR-0004 (MCP/token auth seam), ADR-0012 (Backend
// Platform and API Shape).
package clicmd

import (
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/stump-wtf/cairn/internal/cliconfig"
)

// IOStreams lets tests substitute stdin/stdout/stderr instead of the
// process's real streams.
type IOStreams struct {
	In     io.Reader
	Out    io.Writer
	ErrOut io.Writer
}

// globalFlags holds the persistent flag destinations shared by every
// subcommand, bound once on the root command. title/ttl/mediaType/noCopy/
// concurrency are only meaningful to the ingest commands (bare `cairn` and
// `cairn add`) but are bound at the root so both share one flag definition
// rather than two independently-drifting copies (SPEC-0008 "`--ttl`,
// `--title` flags").
type globalFlags struct {
	apiURL  string
	token   string
	jsonOut bool
	verbose bool

	title       string
	ttl         string
	tags        []string
	replyTo     []string
	derivedFrom []string
	follows     []string
	traceparent string
	redact      string
	mediaType   string
	noCopy      bool
	concurrency int
}

// NewRootCmd builds the full `cairn` command tree. streams lets callers
// (main, tests) control I/O; configOverride, when non-nil, replaces the
// default ~/.config/cairn/config.toml lookup — tests use it to avoid
// touching the real filesystem.
func NewRootCmd(streams IOStreams, configPathOverride string) *cobra.Command {
	flags := &globalFlags{}

	root := &cobra.Command{
		Use:   "cairn [file...]",
		Short: "cairn is pbcopy for Cairn: pipe or pass files in, get a shareable link back",
		Long: `cairn pipes or passes content and files in and prints a shareable,
agent-native short link back — printed to stdout and, on an
interactive terminal, copied to the clipboard.

  cat notes.md | cairn        create one artifact from stdin
  cairn report.pdf            create one artifact from a file
  cairn add a.png b.log c.sql push several files as one bundle
  cairn read mcp://cairn/9qz1a print an artifact's body (or a bundle's files)
  cairn comment 9qz1a "note"  comment on an artifact
  cairn comments 9qz1a      list an artifact's comments
  cairn run run.json        create a run (an agent trace) from a run JSON file
  cairn run append 9qz1a p1.json p2.json   page spans into an open run
  cairn run close 9qz1a     close a run last; a closed run refuses appends
  cairn run output 9qz1a s2 fetch one span's oversized output, raw
  cairn delete 9qz1a        delete an artifact you own (human tokens only)
  cairn login                 authenticate with a Cairn server
  cairn whoami                show the current authentication state
  cairn logout                revoke this machine's session

cairn carries no domain logic: expiry, access policy, and provenance are
decided by the server and only ever displayed here (SPEC-0008).`,
		Version:       VersionString(),
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIngest(cmd, streams, flags, configPathOverride, args)
		},
	}
	root.SetVersionTemplate("cairn version {{.Version}}\n")
	root.SetOut(streams.Out)
	root.SetErr(streams.ErrOut)
	root.SetIn(streams.In)

	root.PersistentFlags().StringVar(&flags.apiURL, "url", "", "API base URL (env CAIRN_URL, default "+cliconfig.DefaultAPIBaseURL+")")
	root.PersistentFlags().StringVar(&flags.token, "token", "", "bearer token (env CAIRN_TOKEN)")
	root.PersistentFlags().BoolVar(&flags.jsonOut, "json", false, "emit machine-readable JSON instead of human-readable output")
	root.PersistentFlags().BoolVarP(&flags.verbose, "verbose", "v", false, "structured diagnostic output on stderr (tokens redacted)")
	root.PersistentFlags().StringVar(&flags.title, "title", "", "optional display title for the artifact/bundle")
	root.PersistentFlags().StringVar(&flags.ttl, "ttl", "", "request an expiry (e.g. \"24h\", \"7d\"); the server decides whether to honor it")
	root.PersistentFlags().StringArrayVar(&flags.tags, "tag", nil, "attach a routing tag; repeatable or comma-separated (e.g. --tag handoff --tag lane:auto)")
	root.PersistentFlags().StringArrayVar(&flags.replyTo, "reply-to", nil, "declare this artifact a reply to an artifact id; repeatable or comma-separated (SPEC-0024)")
	root.PersistentFlags().StringArrayVar(&flags.derivedFrom, "derived-from", nil, "declare this artifact derived from an artifact id; repeatable or comma-separated (SPEC-0024)")
	root.PersistentFlags().StringArrayVar(&flags.follows, "follows", nil, "declare this artifact follows an artifact id; repeatable or comma-separated (SPEC-0024)")
	root.PersistentFlags().StringVar(&flags.traceparent, "traceparent", os.Getenv("TRACEPARENT"), "W3C traceparent to record with the create (env TRACEPARENT); a malformed value is ignored")
	root.PersistentFlags().StringVar(&flags.redact, "redact", "", "store detected credentials as [REDACTED] instead of refusing the upload; the only value is mask")
	root.PersistentFlags().StringVar(&flags.mediaType, "type", "", "override the detected Content-Type")
	root.PersistentFlags().BoolVar(&flags.noCopy, "no-copy", false, "never copy the resulting link to the clipboard")
	root.PersistentFlags().IntVar(&flags.concurrency, "concurrency", defaultUploadConcurrency, "bounded worker pool size for `cairn add`'s local file preparation")

	// A flag-parse error (unknown flag, bad value) is a usage error by
	// definition; wrap it so cliexit maps it to exit code 2 and print it
	// through the same formatter as every other error for one consistent,
	// greppable stderr shape.
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		return usageErrorf("%v", err)
	})

	root.AddCommand(
		newAddCmd(streams, flags, configPathOverride),
		newCommentCmd(streams, flags, configPathOverride),
		newCommentsCmd(streams, flags, configPathOverride),
		newLoginCmd(streams, flags, configPathOverride),
		newLogoutCmd(streams, flags, configPathOverride),
		newDeleteCmd(streams, flags, configPathOverride),
		newReadCmd(streams, flags, configPathOverride),
		newRunCmd(streams, flags, configPathOverride),
		newSearchCmd(streams),
		newWhoamiCmd(streams, flags, configPathOverride),
		newServeCmd(streams),
	)

	return root
}

// resolveConfig applies the standard flag → env → file → default
// precedence (internal/cliconfig) using this invocation's global flags.
func resolveConfig(flags *globalFlags, configPathOverride string) (*cliconfig.Config, error) {
	return cliconfig.Resolve(cliconfig.Options{
		FlagAPIBaseURL: flags.apiURL,
		FlagToken:      flags.token,
		ConfigPath:     configPathOverride,
	})
}
