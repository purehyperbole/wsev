package wsev

import (
	"math/rand"
	"testing"
)

func TestHeapDelete(t *testing.T) {
	var h heap

	r := rand.New(rand.NewSource(1829462))

	cs := make([]*Conn, 10000)

	for i := 0; i < 100; i++ {
		k := r.Intn(10000)
		c := &Conn{}
		c.Set(k)
		cs[k] = c
		h.push(int64(k), c)
	}

	h.delete(cs[4668])
	h.delete(cs[883])
	h.delete(cs[9311])

	var last int

	for i := 0; i < 97; i++ {
		c := h.pop()

		if c.Get().(int) < last {
			t.FailNow()
		}

		last = c.Get().(int)
	}
}

func TestHeapIncrease(t *testing.T) {
	var h heap

	r := rand.New(rand.NewSource(1829462))

	cs := make([]*Conn, 10000)

	for i := 0; i < 100; i++ {
		k := r.Intn(10000)
		c := &Conn{}
		c.Set(k)
		cs[k] = c
		h.push(int64(k), c)
	}

	increased := []*Conn{cs[4668], cs[883], cs[9311]}

	for i := range increased {
		increased[i].Set(10000 + i)
		h.increase(increased[i], int64(10000+i))
	}

	var last int

	for i := 0; i < 97; i++ {
		c := h.pop()

		if c.Get().(int) < last {
			t.FailNow()
		}

		last = c.Get().(int)
	}

	AssertEqual(t, increased[0], h.pop())
	AssertEqual(t, increased[1], h.pop())
	AssertEqual(t, increased[2], h.pop())
}

func TestHeapDeleteKeepsInvariant(t *testing.T) {
	r := rand.New(rand.NewSource(1))

	for trial := 0; trial < 1000; trial++ {
		var h heap

		conns := make([]*Conn, 32)

		for i := range conns {
			conns[i] = &Conn{}
			h.push(int64(r.Intn(1000)), conns[i])
		}

		for i := 0; i < 16; i++ {
			h.delete(conns[r.Intn(len(conns))])

			for j := 1; j < len(h); j++ {
				if h[parentIndex(j)].key > h[j].key {
					t.Fatalf("trial %d: heap invariant broken at index %d", trial, j)
				}
			}

			for j := range h {
				if int(h[j].value.heapindex.Load()) != j {
					t.Fatalf("trial %d: stale heap index at %d", trial, j)
				}
			}
		}
	}
}

func TestHeapZeroesRemovedSlotsAndHandlesEqualOrSmallerKeys(t *testing.T) {
	var h heap

	c1 := &Conn{}
	c2 := &Conn{}
	c3 := &Conn{}

	h.push(100, c1)
	h.push(100, c2)
	h.push(100, c3)

	// Equal key update must not churn heap indices.
	idxBefore := c1.heapindex.Load()
	h.increase(c1, 100)
	RequireEqual(t, idxBefore, c1.heapindex.Load())

	// Decreasing a key must sift up and maintain heap invariant.
	h.increase(c3, 50)
	RequireEqual(t, int32(0), c3.heapindex.Load())

	// Pop and delete must clear trailing pointers in backing array.
	RequireEqual(t, c3, h.pop())
	backing := h[:cap(h)]
	RequireTrue(t, backing[len(h)].value == nil)

	h.delete(c2)
	RequireTrue(t, backing[len(h)].value == nil)

	RequireEqual(t, c1, h.pop())
	RequireTrue(t, backing[0].value == nil)
}
