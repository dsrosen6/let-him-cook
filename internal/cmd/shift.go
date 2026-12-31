package cmd

import (
	"fmt"
	"os"
	"strconv"

	"github.com/dsrosen6/let-him-cook/internal/claude"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"github.com/spf13/cobra"
)

// The commands here are what systemd starts at the times of a schedule. Nobody types
// them.

func newNoteStartCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:    "note-start REPO JOB ENTRY",
		Short:  "Write down which entry of a job's schedule starts now",
		Hidden: true,
		Args:   cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[2] == schedule.Rehearsal {
				// It may lack what a run needs, which only the shift can say.
				r, err := crashReporter(outside, args[0], cmd.OutOrStdout())
				if err != nil {
					return err
				}
				return r.NoteRehearsal(args[1])
			}
			entry, err := strconv.Atoi(args[2])
			if err != nil {
				return fmt.Errorf("%q isn't the number of an entry", args[2])
			}
			r, err := runner(outside, args[0], cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return r.NoteStart(args[1], entry)
		},
	}
}

func newShiftCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:    "shift REPO JOB",
		Short:  "Take one run after another, as the last start of a job's schedule allows",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, lacks := runner(outside, args[0], cmd.OutOrStdout())
			if lacks != nil {
				var err error
				if r, err = crashReporter(outside, args[0], cmd.OutOrStdout()); err != nil {
					return err
				}
				r.Lacks = lacks
				r.Claude, _ = claude.Program()
			}
			return r.Shift(cmd.Context(), args[1])
		},
	}
}

func newReportCrashCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:    "report-crash REPO JOB",
		Short:  "Record that the runner of a job crashed, and report it on GitHub",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := crashReporter(outside, args[0], cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return r.ReportCrash(cmd.Context(), args[1], os.Getenv("MONITOR_SERVICE_RESULT"))
		},
	}
}
