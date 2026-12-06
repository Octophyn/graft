package jobs

import (
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// The jobs of the service, for the API descriptor (graft.api.json, Graft
// Docs, graft api check): every job declared with Define and its payload,
// whether this application handles it, and the schedules that fire it. A
// payload is a contract with the jobs already queued in the database, so
// graft api check reports an incompatible change to one.

type declaredJob struct {
	payload reflect.Type
	def     defaults
}

var (
	jobsMu   sync.Mutex
	declared = map[string]declaredJob{}
)

// declareJob records a job for the descriptor; the first declaration of a
// name wins.
func declareJob[T any](name string, d defaults) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if _, ok := declared[name]; !ok {
		declared[name] = declaredJob{payload: reflect.TypeFor[T](), def: d}
	}
}

// catalog reports the jobs; the module supplies it, so the jobs appear even
// in a service that only enqueues them.
type catalog struct {
	mu sync.Mutex
	w  *Worker
	s  *Scheduler
}

func (c *catalog) set(w *Worker, s *Scheduler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w != nil {
		c.w = w
	}
	if s != nil {
		c.s = s
	}
}

// Surface implements graft.SurfaceDescriber.
func (c *catalog) Surface() graft.Surface {
	c.mu.Lock()
	w, s := c.w, c.s
	c.mu.Unlock()
	byName := map[string]*graft.JobInfo{}
	get := func(name string) *graft.JobInfo {
		j := byName[name]
		if j == nil {
			j = &graft.JobInfo{Name: name}
			byName[name] = j
		}
		return j
	}
	jobsMu.Lock()
	for name, d := range declared {
		j := get(name)
		j.Payload = graft.TypeRef{Go: d.payload}
		j.Queue, j.Priority, j.MaxAttempts = d.def.queue, d.def.priority, d.def.maxAttempts
	}
	jobsMu.Unlock()
	if w != nil {
		w.mu.RLock()
		for name, h := range w.handlers {
			j := get(name)
			j.Handled, j.Timeout = true, h.timeout
		}
		w.mu.RUnlock()
	}
	if s != nil {
		s.mu.Lock()
		for _, e := range s.entries {
			name := e.jobName
			if name == "" {
				name = "batch:" + e.name // AddBatch: a batch of jobs, built on each tick
			}
			j := get(name)
			j.Schedules = append(j.Schedules, graft.ScheduleInfo{Name: e.name, Schedule: describeSchedule(e.sched),
				CatchUp: catchUpDoc(e), Overlap: e.overlap})
		}
		s.mu.Unlock()
	}
	var out graft.Surface
	for _, j := range byName {
		sort.Slice(j.Schedules, func(a, b int) bool { return j.Schedules[a].Name < j.Schedules[b].Name })
		out.Jobs = append(out.Jobs, *j)
	}
	sort.Slice(out.Jobs, func(a, b int) bool { return out.Jobs[a].Name < out.Jobs[b].Name })
	return out
}

func describeSchedule(s Schedule) string {
	switch v := s.(type) {
	case every:
		return "every " + time.Duration(v).String()
	case fixedDelay:
		return "fixed delay " + time.Duration(v).String()
	case *cronExpr:
		if v.loc != nil && v.loc != time.UTC {
			return v.spec + " (" + v.loc.String() + ")"
		}
		return v.spec
	}
	if st, ok := s.(fmt.Stringer); ok {
		return st.String()
	}
	return fmt.Sprintf("%T", s)
}

func catchUpDoc(e *entry) string {
	switch {
	case !e.catchUp:
		return ""
	case e.all > 0:
		return fmt.Sprintf("all (up to %d)", e.all)
	}
	return "latest"
}
