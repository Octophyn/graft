package events

import (
	"sort"

	"github.com/Octophyn/graft"
)

// Surface implements graft.SurfaceDescriber: each event type with a
// subscriber, and how each subscriber runs, for the API descriptor and
// Graft Docs.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
func (b *Bus) Surface() graft.Surface {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out graft.Surface
	index := map[string]int{}
	for _, s := range b.subs {
		key := s.typ.String()
		i, ok := index[key]
		if !ok {
			i = len(out.Events)
			index[key] = i
			out.Events = append(out.Events, graft.EventInfo{Type: graft.TypeRef{Go: s.typ}})
		}
		out.Events[i].Subscribers = append(out.Events[i].Subscribers,
			graft.SubscriberInfo{Name: s.name, Async: s.async, AfterCommit: s.afterCommit})
	}
	sort.Slice(out.Events, func(i, j int) bool { return out.Events[i].Type.Go.String() < out.Events[j].Type.Go.String() })
	return out
}
