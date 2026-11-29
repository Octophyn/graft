package main

import (
	"fmt"
	"strings"
)

// parseArgs splits args into positional arguments and --key value / --key=value
// flags. Only keys in allowed are accepted.
func parseArgs(args []string, allowed ...string) (pos []string, flags map[string]string, err error) {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	flags = map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			pos = append(pos, a)
			continue
		}
		key, val, has := strings.Cut(a[2:], "=")
		if !ok[key] {
			return nil, nil, fmt.Errorf("unknown flag --%s", key)
		}
		if !has {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag --%s needs a value", key)
			}
			i++
			val = args[i]
		}
		flags[key] = val
	}
	return pos, flags, nil
}
