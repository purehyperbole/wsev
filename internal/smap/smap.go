// Package smap is a generic, concurrent, lock-free-read map — a de-internalized
// and trimmed fork of the Go runtime's internal/sync.HashTrieMap (the hash-trie
// that backs sync.Map), made generic over a comparable key and any value so it
// stores them inline with no interface boxing.
//
// Differences from the upstream fork:
//   - keys are hashed with hash/maphash directly (no pluggable hash function:
//     an indirect call per lookup is measurable at these sizes);
//   - no lazy initialization (New does it), removing an atomic load per op;
//   - CompareAndSwap/CompareAndDelete/Clear/All/Swap and the unsafe value-equal
//     function are dropped — the inbox index does not use them.
//
// Upstream: go/src/internal/sync/hashtriemap.go. Reconcile on Go upgrades.
package smap

import (
	"hash/maphash"
	"sync"
	"sync/atomic"
	"unsafe"
)

// wordBits is the number of bits in a uintptr (the width of the trie hash).
const wordBits = 8 * uint(unsafe.Sizeof(uintptr(0)))

const (
	nChildrenLog2 = 4
	nChildren     = 1 << nChildrenLog2
	nChildrenMask = nChildren - 1
)

// Map is a concurrent hash-trie. Create with New; the zero value is not usable.
type Map[K comparable, V any] struct {
	root atomic.Pointer[indirect[K, V]]
	seed maphash.Seed
}

// New returns an initialized map.
func New[K comparable, V any]() *Map[K, V] {
	m := &Map[K, V]{seed: maphash.MakeSeed()}
	m.root.Store(newIndirectNode[K, V](nil))
	return m
}

func (m *Map[K, V]) hash(key K) uintptr {
	return uintptr(maphash.Comparable(m.seed, key))
}

// Load returns the value stored for key, and whether it was present.
func (m *Map[K, V]) Load(key K) (value V, ok bool) {
	hash := m.hash(key)
	i := m.root.Load()
	hashShift := wordBits
	for hashShift != 0 {
		hashShift -= nChildrenLog2
		n := i.children[(hash>>hashShift)&nChildrenMask].Load()
		if n == nil {
			return *new(V), false
		}
		if n.isEntry {
			return n.entry().lookup(key)
		}
		i = n.indirect()
	}
	panic("smap: ran out of hash bits while iterating")
}

// LoadOrStore returns the existing value for key if present; otherwise it
// stores and returns value. loaded reports whether the value was loaded.
func (m *Map[K, V]) LoadOrStore(key K, value V) (result V, loaded bool) {
	hash := m.hash(key)
	var i *indirect[K, V]
	var hashShift uint
	var slot *atomic.Pointer[node[K, V]]
	var n *node[K, V]
	for {
		i = m.root.Load()
		hashShift = wordBits
		haveInsertPoint := false
		for hashShift != 0 {
			hashShift -= nChildrenLog2
			slot = &i.children[(hash>>hashShift)&nChildrenMask]
			n = slot.Load()
			if n == nil {
				haveInsertPoint = true
				break
			}
			if n.isEntry {
				if v, ok := n.entry().lookup(key); ok {
					return v, true
				}
				haveInsertPoint = true
				break
			}
			i = n.indirect()
		}
		if !haveInsertPoint {
			panic("smap: ran out of hash bits while iterating")
		}
		i.mu.Lock()
		n = slot.Load()
		if (n == nil || n.isEntry) && !i.dead.Load() {
			break
		}
		i.mu.Unlock()
	}
	defer i.mu.Unlock()

	var oldEntry *entry[K, V]
	if n != nil {
		oldEntry = n.entry()
		if v, ok := oldEntry.lookup(key); ok {
			return v, true
		}
	}
	newEntry := newEntryNode(key, value)
	if oldEntry == nil {
		slot.Store(&newEntry.node)
	} else {
		slot.Store(m.expand(oldEntry, newEntry, hash, hashShift, i))
	}
	return value, false
}

// Store sets the value for a key.
func (m *Map[K, V]) Store(key K, value V) {
	hash := m.hash(key)
	var i *indirect[K, V]
	var hashShift uint
	var slot *atomic.Pointer[node[K, V]]
	var n *node[K, V]
	for {
		i = m.root.Load()
		hashShift = wordBits
		haveInsertPoint := false
		for hashShift != 0 {
			hashShift -= nChildrenLog2
			slot = &i.children[(hash>>hashShift)&nChildrenMask]
			n = slot.Load()
			if n == nil || n.isEntry {
				haveInsertPoint = true
				break
			}
			i = n.indirect()
		}
		if !haveInsertPoint {
			panic("smap: ran out of hash bits while iterating")
		}
		i.mu.Lock()
		n = slot.Load()
		if (n == nil || n.isEntry) && !i.dead.Load() {
			break
		}
		i.mu.Unlock()
	}
	defer i.mu.Unlock()

	var oldEntry *entry[K, V]
	if n != nil {
		oldEntry = n.entry()
		newEntry, swapped := oldEntry.swap(key, value)
		if swapped {
			slot.Store(&newEntry.node)
			return
		}
	}
	newEntry := newEntryNode(key, value)
	if oldEntry == nil {
		slot.Store(&newEntry.node)
	} else {
		slot.Store(m.expand(oldEntry, newEntry, hash, hashShift, i))
	}
}

func (m *Map[K, V]) expand(oldEntry, newEntry *entry[K, V], newHash uintptr, hashShift uint, parent *indirect[K, V]) *node[K, V] {
	oldHash := m.hash(oldEntry.key)
	if oldHash == newHash {
		newEntry.overflow.Store(oldEntry)
		return &newEntry.node
	}
	newIndirect := newIndirectNode(parent)
	top := newIndirect
	for {
		if hashShift == 0 {
			panic("smap: ran out of hash bits while inserting (data race?)")
		}
		hashShift -= nChildrenLog2
		oi := (oldHash >> hashShift) & nChildrenMask
		ni := (newHash >> hashShift) & nChildrenMask
		if oi != ni {
			newIndirect.children[oi].Store(&oldEntry.node)
			newIndirect.children[ni].Store(&newEntry.node)
			break
		}
		nextIndirect := newIndirectNode(newIndirect)
		newIndirect.children[oi].Store(&nextIndirect.node)
		newIndirect = nextIndirect
	}
	return &top.node
}

// LoadAndDelete deletes the value for key, returning the previous value if any.
func (m *Map[K, V]) LoadAndDelete(key K) (value V, loaded bool) {
	hash := m.hash(key)
	i, hashShift, slot, n := m.find(key, hash)
	if n == nil {
		if i != nil {
			i.mu.Unlock()
		}
		return *new(V), false
	}
	v, e, loaded := n.entry().loadAndDelete(key)
	if !loaded {
		i.mu.Unlock()
		return *new(V), false
	}
	if e != nil {
		slot.Store(&e.node)
		i.mu.Unlock()
		return v, true
	}
	slot.Store(nil)
	for i.parent != nil && i.empty() {
		if hashShift == wordBits {
			panic("smap: ran out of hash bits while iterating")
		}
		hashShift += nChildrenLog2
		parent := i.parent
		parent.mu.Lock()
		i.dead.Store(true)
		parent.children[(hash>>hashShift)&nChildrenMask].Store(nil)
		i.mu.Unlock()
		i = parent
	}
	i.mu.Unlock()
	return v, true
}

// Delete deletes the value for a key, reporting whether it was present.
func (m *Map[K, V]) Delete(key K) (deleted bool) {
	_, deleted = m.LoadAndDelete(key)
	return deleted
}

// CompareAndDelete deletes the entry for key if its value equals old.
func CompareAndDelete[K, V comparable](m *Map[K, V], key K, old V) (deleted bool) {
	hash := m.hash(key)
	i, hashShift, slot, n := m.find(key, hash)
	if n == nil {
		if i != nil {
			i.mu.Unlock()
		}
		return false
	}
	e, deleted := compareAndDeleteEntry(n.entry(), key, old)
	if !deleted {
		i.mu.Unlock()
		return false
	}
	if e != nil {
		slot.Store(&e.node)
		i.mu.Unlock()
		return true
	}
	slot.Store(nil)
	for i.parent != nil && i.empty() {
		if hashShift == wordBits {
			panic("smap: ran out of hash bits while iterating")
		}
		hashShift += nChildrenLog2
		parent := i.parent
		parent.mu.Lock()
		i.dead.Store(true)
		parent.children[(hash>>hashShift)&nChildrenMask].Store(nil)
		i.mu.Unlock()
		i = parent
	}
	i.mu.Unlock()
	return true
}

func compareAndDeleteEntry[K, V comparable](head *entry[K, V], key K, old V) (*entry[K, V], bool) {
	if head.key == key {
		if head.value != old {
			return head, false
		}
		return head.overflow.Load(), true
	}
	i := &head.overflow
	e := i.Load()
	for e != nil {
		if e.key == key {
			if e.value != old {
				return head, false
			}
			i.Store(e.overflow.Load())
			return head, true
		}
		i = &e.overflow
		e = e.overflow.Load()
	}
	return head, false
}

func (m *Map[K, V]) find(key K, hash uintptr) (i *indirect[K, V], hashShift uint, slot *atomic.Pointer[node[K, V]], n *node[K, V]) {
	for {
		i = m.root.Load()
		hashShift = wordBits
		found := false
		for hashShift != 0 {
			hashShift -= nChildrenLog2
			slot = &i.children[(hash>>hashShift)&nChildrenMask]
			n = slot.Load()
			if n == nil {
				i = nil
				return
			}
			if n.isEntry {
				if _, ok := n.entry().lookup(key); !ok {
					i = nil
					n = nil
					return
				}
				found = true
				break
			}
			i = n.indirect()
		}
		if !found {
			panic("smap: ran out of hash bits while iterating")
		}
		i.mu.Lock()
		n = slot.Load()
		if !i.dead.Load() && (n == nil || n.isEntry) {
			return
		}
		i.mu.Unlock()
	}
}

// Range calls f for each key and value present in the map until f returns false.
func (m *Map[K, V]) Range(f func(K, V) bool) {
	m.iter(m.root.Load(), f)
}

func (m *Map[K, V]) iter(i *indirect[K, V], yield func(K, V) bool) bool {
	for j := range i.children {
		n := i.children[j].Load()
		if n == nil {
			continue
		}
		if !n.isEntry {
			if !m.iter(n.indirect(), yield) {
				return false
			}
			continue
		}
		e := n.entry()
		for e != nil {
			if !yield(e.key, e.value) {
				return false
			}
			e = e.overflow.Load()
		}
	}
	return true
}

type indirect[K comparable, V any] struct {
	node[K, V]
	dead     atomic.Bool
	mu       sync.Mutex
	parent   *indirect[K, V]
	children [nChildren]atomic.Pointer[node[K, V]]
}

func newIndirectNode[K comparable, V any](parent *indirect[K, V]) *indirect[K, V] {
	return &indirect[K, V]{node: node[K, V]{isEntry: false}, parent: parent}
}

func (i *indirect[K, V]) empty() bool {
	for j := range i.children {
		if i.children[j].Load() != nil {
			return false
		}
	}
	return true
}

type entry[K comparable, V any] struct {
	node[K, V]
	overflow atomic.Pointer[entry[K, V]]
	key      K
	value    V
}

func newEntryNode[K comparable, V any](key K, value V) *entry[K, V] {
	return &entry[K, V]{node: node[K, V]{isEntry: true}, key: key, value: value}
}

func (e *entry[K, V]) lookup(key K) (V, bool) {
	for e != nil {
		if e.key == key {
			return e.value, true
		}
		e = e.overflow.Load()
	}
	return *new(V), false
}

func (head *entry[K, V]) swap(key K, new V) (*entry[K, V], bool) {
	if head.key == key {
		e := newEntryNode(key, new)
		if chain := head.overflow.Load(); chain != nil {
			e.overflow.Store(chain)
		}
		return e, true
	}
	i := &head.overflow
	e := i.Load()
	for e != nil {
		if e.key == key {
			eNew := newEntryNode(key, new)
			eNew.overflow.Store(e.overflow.Load())
			i.Store(eNew)
			return head, true
		}
		i = &e.overflow
		e = e.overflow.Load()
	}
	return head, false
}

func (head *entry[K, V]) loadAndDelete(key K) (V, *entry[K, V], bool) {
	if head.key == key {
		return head.value, head.overflow.Load(), true
	}
	i := &head.overflow
	e := i.Load()
	for e != nil {
		if e.key == key {
			i.Store(e.overflow.Load())
			return e.value, head, true
		}
		i = &e.overflow
		e = e.overflow.Load()
	}
	return *new(V), head, false
}

// node is the polymorphic header for an entry or indirect node.
type node[K comparable, V any] struct {
	isEntry bool
}

func (n *node[K, V]) entry() *entry[K, V] {
	return (*entry[K, V])(unsafe.Pointer(n))
}

func (n *node[K, V]) indirect() *indirect[K, V] {
	return (*indirect[K, V])(unsafe.Pointer(n))
}
