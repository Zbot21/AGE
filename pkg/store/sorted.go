package store

import (
	"slices"
	"sort"
	"strings"
)

// sortedMap is a string-keyed map that is always in key order. Entries live in
// bounded chunks, so inserts and deletes cost O(log n + chunkMax) and reads
// never mutate the structure.
type sortedMap[V any] struct {
	chunks [][]pair[V]
	n      int
}

type pair[V any] struct {
	key string
	val V
}

const chunkMax = 256

// find returns the chunk that may hold key and the position within it.
func (m *sortedMap[V]) find(key string) (c, i int, ok bool) {
	c = sort.Search(len(m.chunks), func(c int) bool {
		ch := m.chunks[c]
		return ch[len(ch)-1].key >= key
	})
	if c == len(m.chunks) {
		return c, 0, false
	}
	i, ok = slices.BinarySearchFunc(m.chunks[c], key, func(p pair[V], k string) int { return strings.Compare(p.key, k) })
	return c, i, ok
}

func (m *sortedMap[V]) len() int {
	if m == nil {
		return 0
	}
	return m.n
}

func (m *sortedMap[V]) get(key string) (V, bool) {
	if m != nil {
		if c, i, ok := m.find(key); ok {
			return m.chunks[c][i].val, true
		}
	}
	var zero V
	return zero, false
}

func (m *sortedMap[V]) set(key string, val V) {
	c, i, ok := m.find(key)
	if ok {
		m.chunks[c][i].val = val
		return
	}
	m.n++
	if len(m.chunks) == 0 {
		m.chunks = append(m.chunks, []pair[V]{{key, val}})
		return
	}
	if c == len(m.chunks) { // larger than everything: append to the last chunk
		c--
		i = len(m.chunks[c])
	}
	ch := slices.Insert(m.chunks[c], i, pair[V]{key, val})
	m.chunks[c] = ch
	if len(ch) > chunkMax {
		half := len(ch) / 2
		if i == len(ch)-1 {
			half = len(ch) - 1 // ascending bulk load keeps chunks full
		}
		right := slices.Clone(ch[half:])
		clear(ch[half:])
		m.chunks[c] = ch[:half:half]
		m.chunks = slices.Insert(m.chunks, c+1, right)
	}
}

func (m *sortedMap[V]) delete(key string) {
	if m == nil {
		return
	}
	c, i, ok := m.find(key)
	if !ok {
		return
	}
	m.n--
	if len(m.chunks[c]) == 1 {
		m.chunks = slices.Delete(m.chunks, c, c+1)
		return
	}
	m.chunks[c] = slices.Delete(m.chunks[c], i, i+1)
}

// cursor walks a sortedMap in key order. A nil map yields an empty cursor.
type cursor[V any] struct {
	m    *sortedMap[V]
	c, i int
}

func (m *sortedMap[V]) seek(key string) cursor[V] {
	if m == nil {
		return cursor[V]{}
	}
	c, i, _ := m.find(key)
	return cursor[V]{m, c, i}
}

func (c *cursor[V]) peek() (string, V, bool) {
	if c.m == nil || c.c >= len(c.m.chunks) {
		var zero V
		return "", zero, false
	}
	p := &c.m.chunks[c.c][c.i]
	return p.key, p.val, true
}

func (c *cursor[V]) next() {
	if c.i++; c.i >= len(c.m.chunks[c.c]) {
		c.c, c.i = c.c+1, 0
	}
}

// merge walks two cursors together in key order, dropping base
// entries for which shadowed reports true, until yield returns false.
func merge[V any](b, o cursor[V], shadowed func(key string, v V) bool, yield func(key string, v V) bool) {
	for {
		bk, bv, bok := b.peek()
		if bok && shadowed != nil && shadowed(bk, bv) {
			b.next()
			continue
		}
		ok, ov, ook := o.peek()
		switch {
		case !bok && !ook:
			return
		case bok && (!ook || bk < ok):
			if !yield(bk, bv) {
				return
			}
			b.next()
		default:
			if !yield(ok, ov) {
				return
			}
			o.next()
		}
	}
}

// indexSet adds or removes an entry in a map of sortedMaps, dropping empties.
func indexSet[V any](idx map[string]*sortedMap[V], bucket, key string, v V) {
	m := idx[bucket]
	if m == nil {
		m = &sortedMap[V]{}
		idx[bucket] = m
	}
	m.set(key, v)
}

func indexDelete[V any](idx map[string]*sortedMap[V], bucket, key string) {
	if m := idx[bucket]; m != nil {
		m.delete(key)
		if m.n == 0 {
			delete(idx, bucket)
		}
	}
}
