package conflict

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
)

func on(op, id string) abi.Mutation { return abi.Mutation{Op: op, EntityID: id} }

func set(id, path string) abi.Mutation {
	return abi.Mutation{Op: "set_prop", EntityID: id, Path: path, Value: abi.Int(1)}
}

func add(id, path string) abi.Mutation {
	return abi.Mutation{Op: "add", EntityID: id, Path: path, AddDelta: 1}
}

func tag(op, id, tag string) abi.Mutation { return abi.Mutation{Op: op, EntityID: id, Tag: tag} }

func rel(op, from, typ, to string) abi.Mutation {
	return abi.Mutation{Op: op, Relation: &abi.RelationDelta{FromID: from, RelType: typ, ToID: to}}
}

func actor(op, id string) abi.Mutation {
	return abi.Mutation{Op: op, Actor: &abi.ActorRecord{ActorID: id}}
}

func event(op, id string) abi.Mutation {
	return abi.Mutation{Op: op, Scheduled: &abi.ScheduledEvent{EventID: id}}
}

func lock(m abi.Mutation, key string) abi.Mutation {
	m.LockKey = key
	return m
}

// batches names them A, B, C...
func batches(lists ...[]abi.Mutation) []abi.CandidateBatch {
	out := make([]abi.CandidateBatch, len(lists))
	for i, l := range lists {
		out[i] = abi.CandidateBatch{BatchID: string(rune('A' + i)), Source: "verb", Priority: i, Mutations: l}
	}
	return out
}

func names(bs []abi.CandidateBatch, accepted []bool) string {
	s := ""
	for i, a := range accepted {
		if a {
			s += bs[i].BatchID
		}
	}
	return s
}

func TestDetectAndResolve(t *testing.T) {
	type ms = []abi.Mutation
	for _, tc := range []struct {
		name          string
		batches       []ms
		want          []string // key, kind, batches
		first, reject string
	}{
		{"nothing", nil, nil, "", ""},
		{"adds accumulate", []ms{{add("e", "n")}, {add("e", "n"), add("e", "n")}, {add("e", "n")}}, nil, "ABC", "ABC"},
		{"add and set", []ms{{add("e", "n")}, {set("e", "n")}, {add("e", "n")}}, []string{"entity:e/n write_write ABC"}, "AC", ""},
		{"set and add", []ms{{set("e", "n")}, {add("e", "n")}, {add("e", "m")}}, []string{"entity:e/n write_write AB"}, "AC", "C"},
		{"add and delete", []ms{{add("e", "n")}, {{Op: "del_prop", EntityID: "e", Path: "n"}}}, []string{"entity:e/n write_write AB"}, "A", ""},
		{"inside another path", []ms{{set("e", "s.hp")}, {set("e", "s")}, {add("e", "s.mp")}, {set("e", "st")}, {set("f", "s")}},
			[]string{"entity:e/s write_write ABC"}, "ACDE", "DE"}, // the two inside get along
		{"deep inside", []ms{{set("e", "a.b")}, {add("e", "a.b.c.d")}, {set("e", "a.x")}, {add("e", "a")}},
			[]string{"entity:e/a write_write ABCD", "entity:e/a.b write_write AB"}, "AC", ""},
		{"add outside", []ms{{add("e", "a")}, {add("e", "a.b")}, {add("e", "a")}}, []string{"entity:e/a write_write ABC"}, "AC", ""},
		{"different targets", []ms{{set("e", "n"), tag("add_tag", "e", "x")}, {set("e", "m"), tag("add_tag", "e", "y")}, {set("f", "n"), on("set_owner", "e")}},
			nil, "ABC", "ABC"},
		{"one batch alone", []ms{{set("e", "n"), set("e", "n"), lock(add("e", "n"), "l"), lock(add("e", "n"), "l"), on("delete", "e")}}, nil, "A", "A"},
		{"same prop", []ms{{set("e", "n")}, {set("e", "n")}, {{Op: "del_prop", EntityID: "e", Path: "n"}}, {set("e", "m")}},
			[]string{"entity:e/n write_write ABC"}, "AD", "D"},
		{"same tag", []ms{{tag("add_tag", "e", "x")}, {tag("del_tag", "e", "x")}}, []string{"entity:e#tag:x write_write AB"}, "A", ""},
		{"same owner", []ms{{on("set_owner", "e")}, {on("set_owner", "e")}}, []string{"entity:e#owner write_write AB"}, "A", ""},
		{"same relation", []ms{{rel("set_rel_meta", "a", "r", "b")}, {rel("link", "a", "r", "b")}, {rel("link", "b", "r", "a")}},
			[]string{"relation:a/r/b write_write AB"}, "AC", "C"},
		{"same actor", []ms{{actor("spawn_actor", "x")}, {actor("spawn_actor", "x")}, {actor("retire_actor", "y")}, {actor("retire_actor", "y")}},
			[]string{"actor:x write_write AB", "actor:y write_write CD"}, "AC", ""},
		{"same event", []ms{{event("cancel_event", "s")}, {event("cancel_event", "s")}, {event("schedule_event", "")}, {event("schedule_event", "")}},
			[]string{"scheduled:s write_write AB"}, "ACD", "CD"},
		{"both create", []ms{{on("create", "e")}, {on("create", "e")}}, []string{"entity:e write_write AB"}, "A", ""},
		{"both delete", []ms{{on("delete", "e")}, {on("delete", "e")}}, []string{"entity:e write_write AB"}, "A", ""},
		{"delete and modify", []ms{{set("e", "n")}, {on("delete", "e")}, {add("e", "m")}, {set("f", "n")}},
			[]string{"entity:e delete_modify ABC"}, "ACD", "D"}, // the two that modify get along
		{"delete first", []ms{{on("delete", "e")}, {set("e", "n")}, {add("e", "m")}}, []string{"entity:e delete_modify ABC"}, "A", ""},
		{"delete the end of a relation", []ms{{rel("link", "a", "r", "e")}, {rel("unlink", "e", "r", "a")}, {on("delete", "e")}, {rel("link", "a", "r", "b")}},
			[]string{"entity:e delete_modify ABC"}, "ABD", "D"},
		{"unlink and modify", []ms{{rel("unlink", "a", "r", "b")}, {rel("set_rel_meta", "a", "r", "b")}}, []string{"relation:a/r/b delete_modify AB"}, "A", ""},
		{"both unlink", []ms{{rel("unlink", "a", "r", "b")}, {rel("unlink", "a", "r", "b")}}, []string{"relation:a/r/b write_write AB"}, "A", ""},
		{"two delete, one modifies", []ms{{on("delete", "e")}, {set("e", "n")}, {on("delete", "e")}},
			[]string{"entity:e delete_modify ABC", "entity:e write_write AC"}, "A", ""},
		{"delete and modify in one batch", []ms{{set("e", "n"), on("delete", "e")}, {set("f", "n")}}, nil, "AB", "AB"},
		{"locks", []ms{{lock(add("e", "n"), "l")}, {lock(add("e", "n"), "l")}, {lock(set("f", "n"), "k")}, {add("e", "n")}},
			[]string{"lock:l lock_contention AB"}, "ACD", "CD"},
		{"a dropped batch blocks nobody", []ms{{set("e", "1")}, {set("e", "1"), set("e", "2")}, {set("e", "2")}},
			[]string{"entity:e/1 write_write AB", "entity:e/2 write_write BC"}, "AC", ""},
		{"several kinds", []ms{{lock(set("e", "n"), "z")}, {lock(set("e", "n"), "z")}, {on("delete", "e")}},
			[]string{"entity:e delete_modify ABC", "entity:e/n write_write AB", "lock:z lock_contention AB"}, "A", ""},
	} {
		bs := batches(tc.batches...)
		s := Detect(bs)
		var got []string
		for _, c := range s.Conflicts() {
			ids := ""
			for _, id := range c.BatchIDs {
				ids += id
			}
			got = append(got, c.ConflictKey+" "+c.Kind+" "+ids)
		}
		if !slices.Equal(got, tc.want) || s.Any() != (len(tc.want) > 0) {
			t.Errorf("%s: conflicts %q, want %q", tc.name, got, tc.want)
		}
		if got := names(bs, s.FirstWins()); got != tc.first {
			t.Errorf("%s: first_wins accepts %q, want %q", tc.name, got, tc.first)
		}
		if got := names(bs, s.RejectAll()); got != tc.reject {
			t.Errorf("%s: reject_all accepts %q, want %q", tc.name, got, tc.reject)
		}
	}
}

func TestCheck(t *testing.T) {
	bs := batches([]abi.Mutation{set("e", "n")}, []abi.Mutation{set("e", "n")}, nil, nil)
	for _, tc := range []struct{ accept, drop, want string }{
		{"A", "B", "ACD"}, {"AB", "", "ABCD"}, {"", "AB", "CD"}, {"AC", "BD", "AC"}, // C and D are in no conflict
		{"A", "", "!"}, {"", "", "!"}, {"AB", "B", "!"}, {"AA", "B", "!"}, {"AX", "B", "!"},
	} {
		out := abi.ConflictOutput{}
		for _, r := range tc.accept {
			out.AcceptedBatchIDs = append(out.AcceptedBatchIDs, string(r))
		}
		for _, r := range tc.drop {
			out.DroppedBatchIDs = append(out.DroppedBatchIDs, string(r))
		}
		got, err := Detect(bs).Check(&out)
		if s := names(bs, got); (err != nil) != (tc.want == "!") || (err == nil && s != tc.want) {
			t.Errorf("accept %q, drop %q: %q, %v", tc.accept, tc.drop, s, err)
		}
	}
}

func TestPolicyNames(t *testing.T) {
	for p, ok := range map[string]bool{"": true, FirstWins: true, RejectAll: true, "script:ration": true, "script:": false, "first_wins": false, "builtin:x": false} {
		if err := CheckPolicy(p); (err == nil) != ok {
			t.Errorf("%q: %v", p, err)
		}
	}
}

// TestAgainstPairs compares Detect with asking of every pair of batches whether
// they conflict, and runs it twice to see that nothing depends on map order.
func TestAgainstPairs(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	ids, paths := []string{"a", "b"}, []string{"x", "y", "x.y", "x.y.z"}
	pick := func(s []string) string { return s[r.IntN(len(s))] }
	gen := func() abi.Mutation {
		m := []abi.Mutation{set(pick(ids), pick(paths)), add(pick(ids), pick(paths)), on("delete", pick(ids)), tag("add_tag", pick(ids), pick(paths)),
			rel("link", pick(ids), "r", pick(ids)), rel("unlink", pick(ids), "r", pick(ids)), actor("spawn_actor", pick(ids))}[r.IntN(7)]
		if r.IntN(6) == 0 {
			m.LockKey = pick(paths)
		}
		return m
	}
	for range 3000 {
		lists := make([][]abi.Mutation, 1+r.IntN(5))
		for i := range lists {
			for range r.IntN(4) {
				lists[i] = append(lists[i], gen())
			}
		}
		bs := batches(lists...)
		s := Detect(bs)
		if again := Detect(bs); !reflect.DeepEqual(s.Conflicts(), again.Conflicts()) {
			t.Fatalf("two runs differ: %v, %v", s.Conflicts(), again.Conflicts())
		}
		pair := map[[2]int]bool{}
		for i := range bs {
			for j := range bs {
				if i != j {
					pair[[2]int{i, j}] = Detect([]abi.CandidateBatch{bs[min(i, j)], bs[max(i, j)]}).Any()
				}
			}
		}
		// Whether two batches clash over a prop, worked out without Detect.
		over := func(x, y abi.CandidateBatch) bool {
			for _, m := range x.Mutations {
				for _, n := range y.Mutations {
					if m.Path == "" || n.Path == "" || m.EntityID != n.EntityID {
						continue
					}
					if m.Path == n.Path && (m.Op != "add" || n.Op != "add") || strings.HasPrefix(m.Path, n.Path+".") || strings.HasPrefix(n.Path, m.Path+".") {
						return true
					}
				}
			}
			return false
		}
		for ij, clash := range pair {
			if over(bs[ij[0]], bs[ij[1]]) && !clash {
				t.Fatalf("%v and %v get along", bs[ij[0]], bs[ij[1]])
			}
		}
		// In first_wins an accepted batch conflicts with no other accepted one, and
		// a dropped batch conflicts with an accepted one before it.
		acc, rej := s.FirstWins(), s.RejectAll()
		for i := range bs {
			any, before := false, false
			for j := range bs {
				if pair[[2]int{i, j}] {
					any = true
					before = before || (j < i && acc[j])
				}
			}
			if rej[i] == any || acc[i] == before {
				t.Fatalf("%s of %v: accepted %v and %v, conflicts %v", bs[i].BatchID, bs, acc, rej, s.Conflicts())
			}
		}
	}
}

func BenchmarkDetect(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		bs := make([]abi.CandidateBatch, n)
		for i := range bs {
			bs[i] = abi.CandidateBatch{BatchID: fmt.Sprint(i), Mutations: []abi.Mutation{
				lock(add(fmt.Sprint("t", i/2), "food"), fmt.Sprint("t", i/2)), add(fmt.Sprint("f", i), "eaten"), set(fmt.Sprint("t", i/3), "last"), rel("link", fmt.Sprint("f", i), "at", fmt.Sprint("t", i/2))}}
		}
		b.Run(fmt.Sprintf("batches=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				Detect(bs).FirstWins()
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n*4), "ns/mutation")
		})
	}
}
