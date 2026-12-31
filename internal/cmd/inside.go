package cmd

import (
	"encoding/json/v2"
	"fmt"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/standin"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
	"github.com/spf13/cobra"
)

// The commands here are the part of the program that runs inside the job unit.
// Nobody types them.

func newHelperCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "helper FOLDER",
		Short:  "Carry out the command in a run's folder, inside the job unit",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return jobunit.Help(cmd.Context(), args[0])
		},
	}
}

func newAttackCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "attack TARGETS",
		Short:  "Try to get out of the job unit, and print what was reached",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var targets jobunit.Targets
			if err := json.Unmarshal([]byte(args[0]), &targets); err != nil {
				return fmt.Errorf("reading the targets: %w", err)
			}
			// A unit without a workspace and a cache would hold, and be useless.
			for _, dir := range []string{".", os.Getenv("XDG_CACHE_HOME")} {
				file, err := os.CreateTemp(dir, ".let-him-cook-")
				if err != nil {
					return fmt.Errorf("writing to the workspace and the cache: %w", err)
				}
				file.Close()
				os.Remove(file.Name())
			}
			return json.MarshalWrite(cmd.OutOrStdout(), jobunit.Attack(cmd.Context(), targets))
		},
	}
}

func newStandInCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "stand-in COMMAND...",
		Short:  "Start Claude Code against an imitation of the Claude API",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		// All of it is the command to start.
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return standin.Run(cmd.Context(), args, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

func newWorkspaceCmd() *cobra.Command {
	parent := &cobra.Command{
		Use:    "workspace",
		Short:  "Make, merge into, reset, pack or clean the workspace, inside the job unit",
		Hidden: true,
		Args:   cobra.NoArgs,
	}
	parent.AddCommand(
		&cobra.Command{
			Use:   "make COMMIT",
			Short: "Create the workspace at a commit",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return workspace.Make(cmd.Context(), args[0])
			},
		},
		&cobra.Command{
			Use:   "merge COMMIT BRANCH",
			Short: "Start to merge a commit of a branch, for a session to finish",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return workspace.Merge(cmd.Context(), args[0], args[1])
			},
		},
		&cobra.Command{
			Use:   "reset COMMIT",
			Short: "Put the workspace back to a commit that it has",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return workspace.Reset(cmd.Context(), args[0])
			},
		},
		&cobra.Command{
			Use:   "pack COMMIT...",
			Short: "Print a git bundle with what the workspace has and these commits don't",
			Args:  cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return workspace.Pack(cmd.Context(), cmd.OutOrStdout(), args...)
			},
		},
		&cobra.Command{
			Use:   "clean",
			Short: "Delete everything in the folder it starts in",
			Args:  cobra.NoArgs,
			RunE:  func(*cobra.Command, []string) error { return workspace.Clean() },
		},
	)
	return parent
}
