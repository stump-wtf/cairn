package clicmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/stump-wtf/cairn/internal/cliclient"
	"github.com/stump-wtf/cairn/internal/id"
)

// newDeleteCmd builds `cairn delete <id>`, the interactive owner-initiated
// delete behind DELETE /v1/artifacts/{id}.
//
// Delete is a human capability by design (ADR-0004): the route is wired with
// requireHuman and the handler refuses an agent principal again, so an agent
// token gets a 403 and this command shows that rather than working around it.
//
// The server answers 204 with no body, so the confirmation states what the
// delete did rather than claiming a server verdict it never sent: the artifact
// row is gone, and a body no live artifact references any more had its metadata
// dropped too. The storage object is left to the reaper, which is why a
// concurrent dedup'd upload is never stranded (ADR-0008).
//
// Governing: ADR-0004 (MCP/token auth seam), ADR-0008 (reference-counted GC),
// SPEC-0008 "Command Surface and REST-Client Boundary".
func newDeleteCmd(streams IOStreams, flags *globalFlags, configPathOverride string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete <id|handle>",
		Short: "Delete an artifact you own",
		Long: `Delete removes an artifact, owner only. It then reads as not found. A body no
live artifact references any more has its metadata dropped too; the storage object
is left to the reaper, so a concurrent dedup'd upload is never stranded.

Accepts a bare id or an mcp://cairn/<id> handle. Delete is human-only: an agent
token gets a 403 from the server.

  cairn delete 9qz1a
  cairn delete mcp://cairn/9qz1a --json`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageErrorf("cairn delete takes exactly one artifact id, got %d arguments", len(args))
			}
			return runDelete(cmd, streams, flags, configPathOverride, args[0])
		},
	}
	return cmd
}

func runDelete(cmd *cobra.Command, streams IOStreams, flags *globalFlags, configPathOverride, rawID string) error {
	cfg, err := resolveConfig(flags, configPathOverride)
	if err != nil {
		return err
	}
	publicID := id.Normalize(rawID)
	if publicID == "" {
		return usageErrorf("no artifact id in %q", rawID)
	}
	if cfg.Token == "" {
		return fmt.Errorf("not authenticated: run `cairn login` (or set --token/CAIRN_TOKEN): %w", cliclient.ErrNotAuthenticated)
	}

	client := cliclient.New(cfg.APIBaseURL, cfg.Token)
	if err := client.DeleteArtifact(cmd.Context(), publicID); err != nil {
		return err
	}

	if flags.verbose {
		fmt.Fprintf(streams.ErrOut, "cairn: verbose: delete id=%s source=%s\n", publicID, cfg.TokenSource)
	}

	if flags.jsonOut {
		return writeJSON(streams.Out, deleteResult{ID: publicID, Deleted: true})
	}

	fmt.Fprintf(streams.Out, "✓ deleted %s\n", publicID)
	fmt.Fprintln(streams.Out, "it now reads as not found; a body no other live artifact references had its metadata dropped too")
	return nil
}

// deleteResult is `cairn delete --json`'s single stdout object.
type deleteResult struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}
