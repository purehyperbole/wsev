package smap

import (
	"sync"
	"testing"
)

func TestCompareAndDelete(t *testing.T) {
	m := New[int, *int]()

	a, b := 1, 2
	m.Store(1000, &a)

	if CompareAndDelete(m, 1000, &b) {
		t.Fatal("deleted with non-matching value")
	}
	if v, ok := m.Load(1000); !ok || v != &a {
		t.Fatal("entry should remain after failed CompareAndDelete")
	}

	if !CompareAndDelete(m, 1000, &a) {
		t.Fatal("failed to delete matching value")
	}
	if _, ok := m.Load(1000); ok {
		t.Fatal("entry should be deleted")
	}

	if CompareAndDelete(m, 1000, &a) {
		t.Fatal("deleted already-missing key")
	}
}

func TestLoadZeroAllocsLargeKey(t *testing.T) {
	m := New[int, *int]()
	v := 42
	for fd := 300; fd < 500; fd++ {
		m.Store(fd, &v)
	}

	allocs := testing.AllocsPerRun(1000, func() {
		got, ok := m.Load(400)
		if !ok || got != &v {
			t.Fatal("unexpected load result")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on Load(400), got %v", allocs)
	}
}

func TestConcurrentCompareAndDelete(t *testing.T) {
	m := New[int, *int]()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := (id*31 + i) % 64
				v := new(int)
				*v = id
				m.Store(key, v)
				_, _ = m.Load(key)
				CompareAndDelete(m, key, v)
			}
		}(g)
	}
	wg.Wait()
}
