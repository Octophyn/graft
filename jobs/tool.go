package jobs

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
)

// The operator commands of the job queue, run through the application binary
// (graft jobs ..., or GRAFT_TOOL="jobs ..." ./app) so they use its database
// and configuration:
//
//	jobs stats
//	jobs dead [--limit N]
//	jobs get <id>
//	jobs retry <id>... --yes | jobs retry --all-dead --yes
//	jobs delete <id>... --yes
//	jobs batches [--status running|done|failed|canceled] [--limit N]
//	jobs batch <id>
//	jobs cancel-batch <id> --yes | jobs retry-batch <id> --yes
//
// Commands that change the queue need --yes.
const toolUsage = "jobs stats | dead [--limit N] | get <id> | retry <id>...|--all-dead --yes | delete <id>... --yes | " +
	"batches [--status s] [--limit N] | batch <id> | cancel-batch <id> --yes | retry-batch <id> --yes"

type toolFlags struct {
	pos          []string
	limit        int
	status       string
	yes, allDead bool
}

func parseToolFlags(args []string) (toolFlags, error) {
	f := toolFlags{limit: 50}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yes":
			f.yes = true
		case a == "--all-dead":
			f.allDead = true
		case a == "--limit" || a == "--status":
			if i+1 >= len(args) {
				return f, fmt.Errorf("%s needs a value", a)
			}
			i++
			if a == "--status" {
				f.status = args[i]
				continue
			}
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return f, fmt.Errorf("--limit wants a positive number")
			}
			f.limit = n
		case strings.HasPrefix(a, "--"):
			return f, fmt.Errorf("unknown flag %s", a)
		default:
			f.pos = append(f.pos, a)
		}
	}
	return f, nil
}

// RunTool implements graft.ToolRunner: the "jobs" operator commands.
//
// Internal: part of the protocol between the graft CLI and applications.
func (q *Queue) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "jobs" {
		return false, nil
	}
	if len(args) == 0 {
		return true, fmt.Errorf("usage: %s", toolUsage)
	}
	f, err := parseToolFlags(args[1:])
	if err != nil {
		return true, err
	}
	needYes := func() error {
		if !f.yes {
			return fmt.Errorf("jobs %s changes the queue: add --yes to confirm", args[0])
		}
		return nil
	}
	needIDs := func() error {
		if len(f.pos) == 0 {
			return fmt.Errorf("jobs %s needs at least one id", args[0])
		}
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	switch args[0] {
	case "stats":
		st, err := q.Stats(ctx)
		if err != nil {
			return true, err
		}
		for _, s := range []string{StatePending, StateRunning, StateWaiting, StateDone, StateDead, StateCanceled} {
			fmt.Fprintf(tw, "%s\t%d\n", s, st[s])
		}
		return true, nil
	case "dead":
		jobs, err := q.Dead(ctx, f.limit)
		if err != nil {
			return true, err
		}
		printJobs(tw, jobs)
		return true, nil
	case "get":
		if err := needIDs(); err != nil {
			return true, err
		}
		j, err := q.Get(ctx, f.pos[0])
		if err != nil {
			return true, err
		}
		printJobs(tw, []Info{j})
		if j.LastError != nil {
			fmt.Fprintf(tw, "\nlast error: %s\n", *j.LastError)
		}
		return true, nil
	case "retry":
		if err := needYes(); err != nil {
			return true, err
		}
		ids := f.pos
		if f.allDead {
			dead, err := q.Dead(ctx, 1000)
			if err != nil {
				return true, err
			}
			for _, j := range dead {
				ids = append(ids, j.ID)
			}
		}
		if len(ids) == 0 {
			return true, fmt.Errorf("jobs retry needs ids or --all-dead")
		}
		for _, id := range ids {
			if err := q.Retry(ctx, id); err != nil {
				return true, fmt.Errorf("retry %s: %w", id, err)
			}
			fmt.Fprintf(tw, "retried %s\n", id)
		}
		return true, nil
	case "delete":
		if err := needYes(); err != nil {
			return true, err
		}
		if err := needIDs(); err != nil {
			return true, err
		}
		for _, id := range f.pos {
			if err := q.Delete(ctx, id); err != nil {
				return true, fmt.Errorf("delete %s: %w", id, err)
			}
			fmt.Fprintf(tw, "deleted %s\n", id)
		}
		return true, nil
	case "batches":
		bs, err := q.Batches(ctx, f.status, f.limit)
		if err != nil {
			return true, err
		}
		printBatches(tw, bs)
		return true, nil
	case "batch":
		if err := needIDs(); err != nil {
			return true, err
		}
		b, err := q.GetBatch(ctx, f.pos[0])
		if err != nil {
			return true, err
		}
		printBatches(tw, []BatchInfo{b})
		members, err := q.BatchJobs(ctx, b.ID, f.limit)
		if err != nil {
			return true, err
		}
		fmt.Fprintln(tw)
		printJobs(tw, members)
		return true, nil
	case "cancel-batch", "retry-batch":
		if err := needYes(); err != nil {
			return true, err
		}
		if err := needIDs(); err != nil {
			return true, err
		}
		op, verb := q.CancelBatch, "cancelled"
		if args[0] == "retry-batch" {
			op, verb = q.RetryBatch, "retried"
		}
		if err := op(ctx, f.pos[0]); err != nil {
			return true, err
		}
		fmt.Fprintf(tw, "%s batch %s\n", verb, f.pos[0])
		return true, nil
	}
	return true, fmt.Errorf("unknown jobs command %q; usage: %s", args[0], toolUsage)
}

func printJobs(w io.Writer, jobs []Info) {
	fmt.Fprintln(w, "ID\tNAME\tQUEUE\tSTATUS\tATTEMPTS\tRUN AT")
	for _, j := range jobs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d/%d\t%s\n", j.ID, j.Name, j.Queue, j.Status, j.Attempts, j.MaxAttempts, j.RunAt.Format("2006-01-02 15:04:05"))
	}
	if len(jobs) == 0 {
		fmt.Fprintln(w, "(none)")
	}
}

func printBatches(w io.Writer, bs []BatchInfo) {
	fmt.Fprintln(w, "ID\tNAME\tMODE\tSTATUS\tDONE\tDEAD\tCANCELED\tTOTAL")
	for _, b := range bs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\n", b.ID, b.Name, b.Mode, b.Status, b.Succeeded, b.Dead, b.Canceled, b.Total)
	}
	if len(bs) == 0 {
		fmt.Fprintln(w, "(none)")
	}
}
