package outbox

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Octophyn/graft/db"
)

// The operator commands of the outbox, run through the application binary
// (graft outbox ..., or GRAFT_TOOL="outbox ..." ./app):
//
//	outbox status
//	outbox parked [--limit N]
//	outbox replay <id>... --yes | outbox replay --all --yes
//	outbox delete <id>... --yes
//
// A parked message failed to publish max_attempts times and is no longer
// tried. replay resets its attempts, so the relay publishes it again (fix
// what made it fail first); delete drops it. Commands that change rows need --yes.
const toolUsage = "outbox status | parked [--limit N] | replay <id>...|--all --yes | delete <id>... --yes"

type parkedRow struct {
	ID        string
	Topic     string
	MsgKey    string
	Attempts  int
	LastError sql.NullString
	CreatedAt time.Time
}

// RunTool implements graft.ToolRunner: the "outbox" operator commands.
//
// Internal: part of the protocol between the graft CLI and applications.
func (o *Outbox) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "outbox" {
		return false, nil
	}
	if len(args) == 0 {
		return true, fmt.Errorf("usage: %s", toolUsage)
	}
	var ids []string
	limit, yes, all := 50, false, false
	for i := 1; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--yes":
			yes = true
		case a == "--all":
			all = true
		case a == "--limit":
			if i+1 >= len(args) {
				return true, fmt.Errorf("--limit needs a value")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return true, fmt.Errorf("--limit wants a positive number")
			}
			limit = n
		case strings.HasPrefix(a, "--"):
			return true, fmt.Errorf("unknown flag %s", a)
		default:
			ids = append(ids, a)
		}
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	switch args[0] {
	case "status":
		n, oldest, err := o.Pending(ctx)
		if err != nil {
			return true, err
		}
		parked, err := o.Parked(ctx)
		if err != nil {
			return true, err
		}
		fmt.Fprintf(tw, "pending\t%d\t(oldest %s)\n", n, oldest.Round(time.Second))
		fmt.Fprintf(tw, "parked\t%d\t(gave up after %d attempts; graft outbox parked)\n", parked, o.liveArg())
		return true, nil
	case "parked":
		rows, err := db.QueryAll[parkedRow](ctx, o.d, "SELECT id, topic, msg_key, attempts, last_error, created_at FROM graft_outbox"+
			" WHERE published_at IS NULL AND NOT "+o.live(1)+" ORDER BY created_at LIMIT "+o.ph(2), o.liveArg(), limit)
		if err != nil {
			return true, err
		}
		fmt.Fprintln(tw, "ID\tTOPIC\tKEY\tATTEMPTS\tCREATED\tLAST ERROR")
		for _, r := range rows {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", r.ID, r.Topic, r.MsgKey, r.Attempts, r.CreatedAt.Format("2006-01-02 15:04:05"), oneLine(r.LastError.String))
		}
		if len(rows) == 0 {
			fmt.Fprintln(tw, "(none)")
		}
		return true, nil
	case "replay", "delete":
		if !yes {
			return true, fmt.Errorf("outbox %s changes the outbox: add --yes to confirm", args[0])
		}
		if len(ids) == 0 && !(all && args[0] == "replay") {
			return true, fmt.Errorf("outbox %s needs ids%s", args[0], map[bool]string{true: " or --all"}[args[0] == "replay"])
		}
		parked := " AND published_at IS NULL AND NOT " + o.live(1)
		var n int64
		if all {
			res, err := o.d.Exec(ctx, "UPDATE graft_outbox SET attempts = 0, last_error = NULL WHERE 1 = 1"+parked, o.liveArg())
			if err != nil {
				return true, err
			}
			n, _ = res.RowsAffected()
		}
		for _, id := range ids {
			// The placeholders appear in argument order (MySQL and SQLite bind ? by position).
			stmt := "UPDATE graft_outbox SET attempts = 0, last_error = NULL WHERE 1 = 1" + parked + " AND id = " + o.ph(2)
			if args[0] == "delete" {
				stmt = "DELETE FROM graft_outbox WHERE 1 = 1" + parked + " AND id = " + o.ph(2)
			}
			res, err := o.d.Exec(ctx, stmt, o.liveArg(), id)
			if err != nil {
				return true, fmt.Errorf("%s %s: %w", args[0], id, err)
			}
			if c, _ := res.RowsAffected(); c == 0 {
				return true, fmt.Errorf("%s: no parked message %s", args[0], id)
			}
			n++
		}
		verb := map[string]string{"replay": "replayed (the relay publishes them again)", "delete": "deleted"}[args[0]]
		fmt.Fprintf(tw, "%d parked message(s) %s\n", n, verb)
		return true, nil
	}
	return true, fmt.Errorf("unknown outbox command %q; usage: %s", args[0], toolUsage)
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}
