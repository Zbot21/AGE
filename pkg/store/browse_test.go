package store

import (
	"fmt"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
)

func TestEntitiesAfter(t *testing.T) {
	g := NewWorldGraph()
	for i := range 3000 { // more than a page of the index
		id := fmt.Sprintf("e%04d", i)
		g.putEntity(id, &abi.Entity{ID: id, Kind: []string{"a", "b", "c"}[i%3]})
	}
	if got := g.KindCounts(); len(got) != 3 || got["b"] != 1000 {
		t.Error(got)
	}
	for _, kind := range []string{"", "b", "none"} {
		for _, after := range []string{"", "e0000", "e1499", "e14995", "e2999", "z"} {
			var got, want []string
			for e := range g.EntitiesAfter(kind, after) {
				got = append(got, e.ID)
			}
			for i := range 3000 {
				if id := fmt.Sprintf("e%04d", i); id > after && (kind == "" || kind == "b" && i%3 == 1) {
					want = append(want, id)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%q after %q: %d entities, want %d", kind, after, len(got), len(want))
			}
		}
	}
}
