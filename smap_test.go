package wsev

import (
	"sync"
	"testing"
)

func TestSmapCompareAndDelete(t *testing.T) {
	m := newSmap[int, *int]()

	a, b := 1, 2
	m.store(1000, &a)

	if smapCompareAndDelete(m, 1000, &b) {
		t.Fatal("deleted with non-matching value")
	}
	if v, ok := m.load(1000); !ok || v != &a {
		t.Fatal("entry should remain after failed smapCompareAndDelete")
	}

	if !smapCompareAndDelete(m, 1000, &a) {
		t.Fatal("failed to delete matching value")
	}
	if _, ok := m.load(1000); ok {
		t.Fatal("entry should be deleted")
	}

	if smapCompareAndDelete(m, 1000, &a) {
		t.Fatal("deleted already-missing key")
	}
}

func TestSmapLoadZeroAllocsLargeKey(t *testing.T) {
	m := newSmap[int, *int]()
	v := 42
	for fd := 300; fd < 500; fd++ {
		m.store(fd, &v)
	}

	allocs := testing.AllocsPerRun(1000, func() {
		got, ok := m.load(400)
		if !ok || got != &v {
			t.Fatal("unexpected load result")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on load(400), got %v", allocs)
	}
}

func TestSmapConcurrentCompareAndDelete(t *testing.T) {
	m := newSmap[int, *int]()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := (id*31 + i) % 64
				v := new(int)
				*v = id
				m.store(key, v)
				_, _ = m.load(key)
				smapCompareAndDelete(m, key, v)
			}
		}(g)
	}
	wg.Wait()
}
