package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const benchUsage = `graft bench save|compare [packages] [--name base] [--bench regexp] [--count 6] [--threshold 10]
  save runs the benchmarks (go test -run ^$ -bench <regexp> -benchmem -count N)
  and stores the output in .graft/bench/<name>.txt. compare runs them again and
  prints each benchmark's median time and allocations against the saved run;
  it exits 1 when one got slower or allocates more by over --threshold percent
  (time) or at all (allocations per op). The stored file is plain go test
  output, so benchstat reads it too.`

func cmdBench(args []string) error {
	if len(args) == 0 || (args[0] != "save" && args[0] != "compare") {
		return fmt.Errorf("usage: %s", benchUsage)
	}
	pos, flags, err := parseArgs(args[1:], "name", "bench", "count", "threshold")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, benchUsage)
	}
	name, re, count := flags["name"], flags["bench"], flags["count"]
	if name == "" {
		name = "base"
	}
	if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return fmt.Errorf("--name is a plain file name")
	}
	if re == "" {
		re = "."
	}
	if count == "" {
		count = "6"
	}
	threshold := 10.0
	if v := flags["threshold"]; v != "" {
		if threshold, err = strconv.ParseFloat(strings.TrimSuffix(v, "%"), 64); err != nil || threshold < 0 {
			return fmt.Errorf("--threshold wants a percentage such as 10")
		}
	}
	if len(pos) == 0 {
		pos = []string{"./..."}
	}
	file := filepath.Join(".graft", "bench", name+".txt")
	var base []byte
	if args[0] == "compare" {
		if base, err = os.ReadFile(file); err != nil {
			return fmt.Errorf("no saved run %s: run graft bench save first", file)
		}
	}
	var out bytes.Buffer
	cmd := exec.Command("go", append([]string{"test", "-run", "^$", "-bench", re, "-benchmem", "-count", count}, pos...)...)
	cmd.Stdout, cmd.Stderr = io.MultiWriter(&out, os.Stderr), os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go test: %w", err)
	}
	if args[0] == "save" {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, out.Bytes(), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "saved %d benchmark(s) to %s\n", len(parseBench(out.Bytes())), file)
		return nil
	}
	if worse := compareBench(os.Stdout, parseBench(base), parseBench(out.Bytes()), threshold); worse > 0 {
		fmt.Fprintf(os.Stderr, "%d benchmark(s) regressed\n", worse)
		return exitError(1)
	}
	return nil
}

// benchResult is the median of a benchmark's runs.
type benchResult struct{ ns, allocs, bytes float64 }

// parseBench reads go test -bench output: "pkg:" lines and Benchmark lines.
func parseBench(data []byte) map[string]benchResult {
	runs := map[string][][3]float64{}
	pkg := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		if p, ok := strings.CutPrefix(line, "pkg: "); ok {
			pkg = strings.TrimSpace(p)
			continue
		}
		f := strings.Fields(line)
		if len(f) < 4 || !strings.HasPrefix(f[0], "Benchmark") {
			continue
		}
		var r [3]float64
		for i := 2; i+1 < len(f); i += 2 {
			v, err := strconv.ParseFloat(f[i], 64)
			if err != nil {
				continue
			}
			switch f[i+1] {
			case "ns/op":
				r[0] = v
			case "allocs/op":
				r[1] = v
			case "B/op":
				r[2] = v
			}
		}
		// Drop the -GOMAXPROCS suffix so runs on another machine still match.
		name := f[0]
		if i := strings.LastIndexByte(name, '-'); i > 0 {
			if _, err := strconv.Atoi(name[i+1:]); err == nil {
				name = name[:i]
			}
		}
		key := name
		if pkg != "" {
			key = pkg + "." + name
		}
		runs[key] = append(runs[key], r)
	}
	res := map[string]benchResult{}
	for k, rs := range runs {
		med := func(j int) float64 {
			v := make([]float64, len(rs))
			for i, r := range rs {
				v[i] = r[j]
			}
			sort.Float64s(v)
			if len(v)%2 == 1 {
				return v[len(v)/2]
			}
			return (v[len(v)/2-1] + v[len(v)/2]) / 2
		}
		res[k] = benchResult{ns: med(0), allocs: med(1), bytes: med(2)}
	}
	return res
}

// compareBench prints the comparison and returns how many regressed.
func compareBench(w io.Writer, base, cur map[string]benchResult, threshold float64) int {
	var names []string
	for k := range cur {
		names = append(names, k)
	}
	sort.Strings(names)
	width := 9
	for _, n := range names {
		width = max(width, len(n))
	}
	fmt.Fprintf(w, "%-*s %12s %12s %8s %10s %10s\n", width, "BENCHMARK", "BASE ns/op", "NOW ns/op", "DELTA", "BASE alloc", "NOW alloc")
	worse := 0
	for _, n := range names {
		c := cur[n]
		b, ok := base[n]
		if !ok {
			fmt.Fprintf(w, "%-*s %12s %12.1f %8s %10s %10.0f\n", width, n, "-", c.ns, "new", "-", c.allocs)
			continue
		}
		delta := 0.0
		if b.ns > 0 {
			delta = (c.ns - b.ns) / b.ns * 100
		}
		mark := ""
		if delta > threshold || c.allocs > b.allocs {
			mark = "  REGRESSED"
			worse++
		}
		fmt.Fprintf(w, "%-*s %12.1f %12.1f %+7.1f%% %10.0f %10.0f%s\n", width, n, b.ns, c.ns, delta, b.allocs, c.allocs, mark)
	}
	return worse
}
