package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type limits struct {
	MaxBatch int           `default:"100" validate:"min=1"`
	Timeout  time.Duration `default:"5s"`
}

func writeCfg(t *testing.T, dir, yaml string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadDir(t *testing.T, dir string) *Config {
	t.Helper()
	c, err := Load(Options{Dir: dir, Profile: "test", LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDynamicReloadsAChangedFile(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\n")
	c := loadDir(t, dir)
	d, err := NewDynamic[limits](c, "limits")
	if err != nil || d.Get().MaxBatch != 10 || d.Get().Timeout != 5*time.Second {
		t.Fatalf("%v %+v", err, d.Get())
	}
	var olds, news []int
	d.OnChange(func(o, n limits) { olds, news = append(olds, o.MaxBatch), append(news, n.MaxBatch) })

	writeCfg(t, dir, "limits:\n  max_batch: 25\n  timeout: 9s\n")
	if err := c.Reload(); err != nil {
		t.Fatal(err)
	}
	if g := d.Get(); g.MaxBatch != 25 || g.Timeout != 9*time.Second {
		t.Fatalf("%+v", g)
	}
	if len(olds) != 1 || olds[0] != 10 || news[0] != 25 {
		t.Fatalf("OnChange: %v %v", olds, news)
	}
	if err := c.Reload(); err != nil || len(olds) != 1 {
		t.Fatalf("an unchanged reload must not notify: %v %v", err, olds)
	}
}

func TestReloadKeepsEverythingWhenAFileIsBroken(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\n")
	c := loadDir(t, dir)
	d, _ := NewDynamic[limits](c, "limits")
	writeCfg(t, dir, "limits: [unclosed\n")
	if err := c.Reload(); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("%v", err)
	}
	if d.Get().MaxBatch != 10 {
		t.Fatal("a broken file must not change the value")
	}
	writeCfg(t, dir, "limits:\n  max_batch: 12\n")
	if err := c.Reload(); err != nil || d.Get().MaxBatch != 12 {
		t.Fatalf("recovers once the file is fixed: %v %+v", err, d.Get())
	}
}

// A reload is all or nothing: one section failing validation keeps every
// section, the files later Binds read, and Explain as they were.
func TestInvalidNewValueRejectsTheWholeReload(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\nother:\n  n: 1\nplain: a\n")
	c := loadDir(t, dir)
	l, _ := NewDynamic[limits](c, "limits")
	type other struct{ N int }
	o, _ := NewDynamic[other](c, "other")
	writeCfg(t, dir, "limits:\n  max_batch: 0\nother:\n  n: 2\nplain: b\n")
	err := c.Reload()
	if err == nil || !strings.Contains(err.Error(), "reload rejected, nothing changed") || !strings.Contains(err.Error(), `"limits"`) {
		t.Fatalf("%v", err)
	}
	if l.Get().MaxBatch != 10 || o.Get().N != 1 {
		t.Fatalf("nothing may change: limits=%+v other=%+v", l.Get(), o.Get())
	}
	if v, _, _ := c.Lookup("plain"); v != "a" {
		t.Fatalf("a rejected reload must not leave its files in place for later Binds: plain=%v", v)
	}
	for _, e := range c.Explain() {
		if e.Key == "limits.max_batch" && e.Value != "10" || e.Key == "other.n" && e.Value != "1" {
			t.Fatalf("Explain must show the values in force, not the rejected ones: %+v", e)
		}
	}
	writeCfg(t, dir, "limits:\n  max_batch: 20\nother:\n  n: 3\nplain: c\n")
	if err := c.Reload(); err != nil || l.Get().MaxBatch != 20 || o.Get().N != 3 {
		t.Fatalf("a valid reload afterwards applies everything: %v %+v %+v", err, l.Get(), o.Get())
	}
}

// Callbacks run after every section is installed, so one sees the others'
// new values; a callback that panics is reported, not fatal.
func TestOnChangeSeesTheWholeReloadAndPanicsAreRecovered(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\nother:\n  n: 1\n")
	c := loadDir(t, dir)
	l, _ := NewDynamic[limits](c, "limits")
	type other struct{ N int }
	o, _ := NewDynamic[other](c, "other")
	var seen int
	l.OnChange(func(_, _ limits) { seen = o.Get().N })
	l.OnChange(func(_, _ limits) { panic("boom") })
	writeCfg(t, dir, "limits:\n  max_batch: 11\nother:\n  n: 2\n")
	err := c.Reload()
	if err == nil || !strings.Contains(err.Error(), "panicked: boom") {
		t.Fatalf("the panic must be reported: %v", err)
	}
	if seen != 2 || l.Get().MaxBatch != 11 {
		t.Fatalf("a callback must see the other sections' new values: seen=%d limits=%+v", seen, l.Get())
	}
}

// Concurrent reloads are serialised: the last file written wins, never an
// older one installed after a newer.
func TestConcurrentReloadsAreSerialised(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 1\n")
	c := loadDir(t, dir)
	l, _ := NewDynamic[limits](c, "limits")
	var wg sync.WaitGroup
	for i := 2; i <= 40; i++ {
		writeCfg(t, dir, "limits:\n  max_batch: "+strconv.Itoa(i)+"\n")
		wg.Add(1)
		go func() { defer wg.Done(); _ = c.Reload() }()
	}
	wg.Wait()
	if err := c.Reload(); err != nil || l.Get().MaxBatch != 40 {
		t.Fatalf("%v %+v", err, l.Get())
	}
}

func TestEnvironmentStillOverridesAReloadedFile(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\n")
	c, _ := Load(Options{Dir: dir, Profile: "test", EnvPrefix: "T", LookupEnv: func(k string) (string, bool) {
		if k == "T_LIMITS_MAX_BATCH" {
			return "77", true
		}
		return "", false
	}})
	d, _ := NewDynamic[limits](c, "limits")
	writeCfg(t, dir, "limits:\n  max_batch: 20\n")
	_ = c.Reload()
	if d.Get().MaxBatch != 77 {
		t.Fatalf("env wins over files: %d", d.Get().MaxBatch)
	}
}

func TestDerivedConfigsShareReload(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\n")
	c := loadDir(t, dir).Defaults(map[string]any{"limits": map[string]any{"timeout": "1s"}}, "defaults")
	d, _ := NewDynamic[limits](c, "limits")
	writeCfg(t, dir, "limits:\n  max_batch: 30\n")
	if err := c.Reload(); err != nil || d.Get().MaxBatch != 30 {
		t.Fatalf("%v %+v", err, d.Get())
	}
}

func TestOnChangeStopAndConcurrentReaders(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 1\n")
	c := loadDir(t, dir)
	d, _ := NewDynamic[limits](c, "limits")
	var calls atomic.Int32
	stop := d.OnChange(func(_, _ limits) { calls.Add(1) })
	var wg sync.WaitGroup
	done := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					if d.Get().MaxBatch < 1 {
						t.Error("torn read")
					}
				}
			}
		}()
	}
	for i := 2; i <= 20; i++ {
		writeCfg(t, dir, "limits:\n  max_batch: "+string(rune('0'+i/10))+string(rune('0'+i%10))+"\n")
		_ = c.Reload()
		if i == 10 {
			stop()
		}
	}
	close(done)
	wg.Wait()
	if n := calls.Load(); n < 5 || n > 12 {
		t.Fatalf("callback ran %d times; it should stop being called after stop()", n)
	}
}

func TestFromMapConfigsReloadHarmlessly(t *testing.T) {
	c := FromMap(map[string]any{"limits": map[string]any{"max_batch": 5}})
	d, err := NewDynamic[limits](c, "limits")
	if err != nil || c.Reload() != nil || d.Get().MaxBatch != 5 {
		t.Fatalf("%v %+v", err, d.Get())
	}
}

func TestOnReloadRunsOnlyAfterAnAppliedReload(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "limits:\n  max_batch: 10\n")
	c := loadDir(t, dir)
	_, _ = NewDynamic[limits](c, "limits")
	var runs int
	stop := c.OnReload(func() { runs++ })
	writeCfg(t, dir, "limits:\n  max_batch: 11\n")
	_ = c.Reload()
	writeCfg(t, dir, "limits:\n  max_batch: 0\n") // rejected
	_ = c.Reload()
	if runs != 1 {
		t.Fatalf("OnReload must run after the applied reload only: %d", runs)
	}
	stop()
	writeCfg(t, dir, "limits:\n  max_batch: 12\n")
	_ = c.Reload()
	if runs != 1 {
		t.Fatal("a stopped hook must not run")
	}
}
