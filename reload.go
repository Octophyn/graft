package graft

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Octophyn/graft/config"
)

// ReloadConfig re-reads the configuration files and applies them to every
// config.Dynamic value, all or nothing (see config.Config.Reload). Running
// applications call it on SIGHUP, and on file changes when WatchConfig is set.
// If a file does not parse or a section fails validation nothing changes, the
// failure is logged and the error returned. Only config.Dynamic values change:
// providers, modules and everything bound at startup keep their values.
func (a *App) ReloadConfig() error {
	err := a.cfg.Reload()
	if err != nil {
		a.log.Warn("configuration reload failed; keeping the previous values", "error", err)
		return err
	}
	a.log.Info("configuration reloaded")
	return nil
}

// WatchConfig makes a running application reload its configuration files when
// they change, checking every interval (at least one second). Without it the
// files are only re-read on SIGHUP or an explicit ReloadConfig call. Only
// config.Dynamic values change; see that type.
func WatchConfig(interval time.Duration) Option {
	return optionFunc(func(a *App) {
		if interval < time.Second {
			interval = time.Second
		}
		a.watchConfig = interval
	})
}

// ProvideDynamicConfig binds section into a *config.Dynamic[T] and makes it
// injectable, so components can read a value that may change at runtime:
//
//	graft.ProvideDynamicConfig[Limits]("limits")
//	func NewBatcher(l *config.Dynamic[Limits]) *Batcher // l.Get().MaxBatch on each use
func ProvideDynamicConfig[T any](section string) Item {
	return Provide(func(c *config.Config) (*config.Dynamic[T], error) { return config.NewDynamic[T](c, section) })
}

// watchReloads reloads on SIGHUP and, when WatchConfig is set, on file
// changes, until ctx ends.
func (a *App) watchReloads(ctx context.Context) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	var tick <-chan time.Time
	var last map[string]string
	if a.watchConfig > 0 {
		t := time.NewTicker(a.watchConfig)
		defer t.Stop()
		tick = t.C
		last = a.configFingerprint()
	}
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			a.log.Info("SIGHUP received")
			_ = a.ReloadConfig()
		case <-tick:
			if now := a.configFingerprint(); !sameFingerprint(last, now) {
				last = now
				_ = a.ReloadConfig()
			}
		}
	}
}

// configFingerprint is the modification time and size of every file the
// configuration reads.
func (a *App) configFingerprint() map[string]string {
	dir := a.configDir
	if dir == "" {
		dir = "."
	}
	fp := map[string]string{}
	for _, name := range []string{"config.yaml", "config-" + a.info.Profile + ".yaml", ".env"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil {
			fp[name] = st.ModTime().Format(time.RFC3339Nano) + "/" + time.Duration(st.Size()).String()
		}
	}
	return fp
}

func sameFingerprint(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
