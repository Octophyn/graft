package cache

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// The operator commands of the caches, run through the application binary
// (graft cache ..., or GRAFT_TOOL="cache ..." ./app) so they reach the same
// shared store (Redis, ...) with its configuration:
//
//	cache invalidate <cache> <key>... [--instance name] --yes
//	cache delete-key <store-key>... [--instance name] --yes
//
// invalidate removes entries of a shared cache by its name and key, stored
// as "<cache>:<key>" (a cache with its own KeyFunc stores the key that
// returns: pass that). delete-key removes exact store keys. Copies held
// inside running processes (memory caches, the first tier of a Tiered cache)
// are not reached: they expire by their TTL.
const toolUsage = "cache invalidate <cache> <key>... [--instance name] --yes | cache delete-key <store-key>... [--instance name] --yes"

// RunTool implements graft.ToolRunner: the "cache" operator commands.
//
// Internal: part of the protocol between the graft CLI and applications.
func (m *Manager) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "cache" {
		return false, nil
	}
	if len(args) == 0 || (args[0] != "invalidate" && args[0] != "delete-key") {
		return true, fmt.Errorf("usage: %s", toolUsage)
	}
	inst, yes := DefaultInstance, false
	var pos []string
	for i := 1; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--yes":
			yes = true
		case a == "--instance":
			if i+1 >= len(args) {
				return true, fmt.Errorf("--instance needs a value")
			}
			i++
			inst = args[i]
		case strings.HasPrefix(a, "--"):
			return true, fmt.Errorf("unknown flag %s", a)
		default:
			pos = append(pos, a)
		}
	}
	if !yes {
		return true, fmt.Errorf("cache %s removes entries: add --yes to confirm", args[0])
	}
	var keys []string
	switch args[0] {
	case "invalidate":
		if len(pos) < 2 {
			return true, fmt.Errorf("cache invalidate needs a cache name and at least one key")
		}
		for _, k := range pos[1:] {
			keys = append(keys, pos[0]+":"+k)
		}
	case "delete-key":
		if len(pos) == 0 {
			return true, fmt.Errorf("cache delete-key needs at least one store key")
		}
		keys = pos
	}
	in, err := m.instance(inst)
	if err != nil {
		return true, err
	}
	if in.store == nil {
		return true, fmt.Errorf("cache instance %q (driver %s) keeps entries inside each process; there is no shared store to change", inst, in.driver)
	}
	for _, k := range keys {
		if err := in.store.Delete(ctx, k); err != nil {
			return true, fmt.Errorf("deleting %s: %w", k, err)
		}
		fmt.Fprintf(out, "deleted %s (instance %s)\n", k, inst)
	}
	return true, nil
}
