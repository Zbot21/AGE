package archive

import "github.com/Zbot21/AGE/pkg/store"

// Cached returns the states in the cache, and the estimate of their size.
func (r *Reader) Cached() (states []*store.State, bytes int64) {
	for _, f := range r.states.frames {
		states = append(states, f.st)
	}
	return states, r.states.used
}
