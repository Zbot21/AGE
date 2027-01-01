package store

import (
	"iter"

	"github.com/Zbot21/AGE/pkg/abi"
)

// KindCounts returns how many entities there are of each kind.
func (g *WorldGraph) KindCounts() map[string]int {
	out := make(map[string]int, len(g.kindIndex))
	for kind, m := range g.kindIndex {
		out[kind] = m.len()
	}
	return out
}

// EntitiesAfter visits the entities of a kind, or of all kinds if that is empty, by
// ID and from the first one after the given ID. It takes no work for those before.
func (g *WorldGraph) EntitiesAfter(kind, id string) iter.Seq[*abi.Entity] {
	return func(yield func(*abi.Entity) bool) {
		var from []cursor[*abi.Entity]
		add := func(m *sortedMap[*abi.Entity]) {
			c := m.seek(id)
			if at, _, ok := c.peek(); ok && at == id {
				c.next()
			}
			from = append(from, c)
		}
		if kind != "" {
			add(g.kindIndex[kind])
		} else {
			for _, m := range g.kindIndex {
				add(m)
			}
		}
		for {
			least, first := -1, ""
			var e *abi.Entity
			for i := range from {
				if at, v, ok := from[i].peek(); ok && (least < 0 || at < first) {
					least, first, e = i, at, v
				}
			}
			if least < 0 || !yield(e) {
				return
			}
			from[least].next()
		}
	}
}
