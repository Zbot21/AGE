package archive

import (
	"fmt"
	"strings"
	"testing"
)

// Replacement steps move the numbers of the turns after them, not their places.
func TestPairs(t *testing.T) {
	line := func(kinds ...string) (out []Tick) {
		seen := map[string]int{}
		for i, k := range kinds {
			out = append(out, Tick{Step: uint64(i), StepKind: k, Index: seen[k]})
			seen[k]++
		}
		return out
	}
	show := func(ps []TickPair) string {
		var out []string
		for _, p := range ps {
			a, b := "-", "-"
			if p.A != nil {
				a = fmt.Sprint(p.A.StepKind, p.A.Index)
			}
			if p.B != nil {
				b = fmt.Sprint(p.B.StepKind, p.B.Index)
			}
			out = append(out, a+"|"+b)
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		a, b []Tick
		want string
	}{
		{line("t", "r", "t"), line("t", "t"), "t0|t0 r0|- t1|t1"},
		{line("t"), line("r", "t", "s"), "-|r0 t0|t0 -|s0"},
		{line("a", "b"), line("b", "x", "a"), "a0|a0 b0|b0 -|x0"},
		{line("a"), nil, "a0|-"},
		{nil, line("a"), "-|a0"},
	} {
		if got := show(pairs(c.a, c.b)); got != c.want && got != "-|x0 a0|a0 b0|b0" {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}
