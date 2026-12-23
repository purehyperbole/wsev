// smap is a generic, concurrent, lock-free-read map — a de-internalized and
// trimmed fork of the Go runtime's internal/sync.HashTrieMap (the hash-trie
// that backs sync.Map), made generic over a comparable key and any value so it
// stores them inline with no interface boxing.
//
// Upstream: go/src/internal/sync/hashtriemap.go. Reconcile on Go upgrades.
package wsev

import (
	"hash/maphash"
	"sync"
	"sync/atomic"
	"unsafe"
)

// smapWordBits is the number of bits in a uintptr (the width of the trie hash).
const smapWordBits = 8 * uint(unsafe.Sizeof(uintptr(0)))

const (
	smapChildrenLog2 = 4
	smapChildren     = 1 << smapChildrenLog2
	smapChildrenMask = smapChildren - 1
)

// smap is a concurrent hash-trie. Create with newSmap; the zero value is not usable.
type smap[K comparable, V any] struct {
	root atomic.Pointer[smapIndirect[K, V]]
	seed maphash.Seed
}

// newSmap returns an initialized map.
func newSmap[K comparable, V any]() *smap[K, V] {
	m := &smap[K, V]{seed: maphash.MakeSeed()}
	m.root.Store(newSmapIndirectNode[K, V](nil))
	return m
}

func (m *smap[K, V]) hash(key K) uintptr {
	return uintptr(maphash.Comparable(m.seed, key))
}

// load returns the value stored for key, and whether it was present.
func (m *smap[K, V]) load(key K) (value V, ok bool) {
	hash := m.hash(key)
	i := m.root.Load()
	hashShift := smapWordBits
	for hashShift != 0 {
		hashShift -= smapChildrenLog2
		n := i.children[(hash>>hashShift)&smapChildrenMask].Load()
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

// loadOrStore returns the existing value for key if present; otherwise it
// stores and returns value. loaded reports whether the value was loaded.
func (m *smap[K, V]) loadOrStore(key K, value V) (result V, loaded bool) {
	hash := m.hash(key)
	var i *smapIndirect[K, V]
	var hashShift uint
	var slot *atomic.Pointer[smapNode[K, V]]
	var n *smapNode[K, V]
	for {
		i = m.root.Load()
		hashShift = smapWordBits
		haveInsertPoint := false
		for hashShift != 0 {
			hashShift -= smapChildrenLog2
			slot = &i.children[(hash>>hashShift)&smapChildrenMask]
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

	var oldEntry *smapEntry[K, V]
	if n != nil {
		oldEntry = n.entry()
		if v, ok := oldEntry.lookup(key); ok {
			return v, true
		}
	}
	newEntry := newSmapEntryNode(key, value)
	if oldEntry == nil {
		slot.Store(&newEntry.smapNode)
	} else {
		slot.Store(m.expand(oldEntry, newEntry, hash, hashShift, i))
	}
	return value, false
}

// store sets the value for a key.
func (m *smap[K, V]) store(key K, value V) {
	hash := m.hash(key)
	var i *smapIndirect[K, V]
	var hashShift uint
	var slot *atomic.Pointer[smapNode[K, V]]
	var n *smapNode[K, V]
	for {
		i = m.root.Load()
		hashShift = smapWordBits
		haveInsertPoint := false
		for hashShift != 0 {
			hashShift -= smapChildrenLog2
			slot = &i.children[(hash>>hashShift)&smapChildrenMask]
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

	var oldEntry *smapEntry[K, V]
	if n != nil {
		oldEntry = n.entry()
		newEntry, swapped := oldEntry.swap(key, value)
		if swapped {
			slot.Store(&newEntry.smapNode)
			return
		}
	}
	newEntry := newSmapEntryNode(key, value)
	if oldEntry == nil {
		slot.Store(&newEntry.smapNode)
	} else {
		slot.Store(m.expand(oldEntry, newEntry, hash, hashShift, i))
	}
}

func (m *smap[K, V]) expand(oldEntry, newEntry *smapEntry[K, V], newHash uintptr, hashShift uint, parent *smapIndirect[K, V]) *smapNode[K, V] {
	oldHash := m.hash(oldEntry.key)
	if oldHash == newHash {
		newEntry.overflow.Store(oldEntry)
		return &newEntry.smapNode
	}
	newIndirect := newSmapIndirectNode(parent)
	top := newIndirect
	for {
		if hashShift == 0 {
			panic("smap: ran out of hash bits while inserting (data race?)")
		}
		hashShift -= smapChildrenLog2
		oi := (oldHash >> hashShift) & smapChildrenMask
		ni := (newHash >> hashShift) & smapChildrenMask
		if oi != ni {
			newIndirect.children[oi].Store(&oldEntry.smapNode)
			newIndirect.children[ni].Store(&newEntry.smapNode)
			break
		}
		nextIndirect := newSmapIndirectNode(newIndirect)
		newIndirect.children[oi].Store(&nextIndirect.smapNode)
		newIndirect = nextIndirect
	}
	return &top.smapNode
}

// loadAndDelete deletes the value for key, returning the previous value if any.
func (m *smap[K, V]) loadAndDelete(key K) (value V, loaded bool) {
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
		slot.Store(&e.smapNode)
		i.mu.Unlock()
		return v, true
	}
	slot.Store(nil)
	for i.parent != nil && i.empty() {
		if hashShift == smapWordBits {
			panic("smap: ran out of hash bits while iterating")
		}
		hashShift += smapChildrenLog2
		parent := i.parent
		parent.mu.Lock()
		i.dead.Store(true)
		parent.children[(hash>>hashShift)&smapChildrenMask].Store(nil)
		i.mu.Unlock()
		i = parent
	}
	i.mu.Unlock()
	return v, true
}

// delete deletes the value for a key, reporting whether it was present.
func (m *smap[K, V]) delete(key K) (deleted bool) {
	_, deleted = m.loadAndDelete(key)
	return deleted
}

// smapCompareAndDelete deletes the entry for key if its value equals old.
func smapCompareAndDelete[K, V comparable](m *smap[K, V], key K, old V) (deleted bool) {
	hash := m.hash(key)
	i, hashShift, slot, n := m.find(key, hash)
	if n == nil {
		if i != nil {
			i.mu.Unlock()
		}
		return false
	}
	e, deleted := smapCompareAndDeleteEntry(n.entry(), key, old)
	if !deleted {
		i.mu.Unlock()
		return false
	}
	if e != nil {
		slot.Store(&e.smapNode)
		i.mu.Unlock()
		return true
	}
	slot.Store(nil)
	for i.parent != nil && i.empty() {
		if hashShift == smapWordBits {
			panic("smap: ran out of hash bits while iterating")
		}
		hashShift += smapChildrenLog2
		parent := i.parent
		parent.mu.Lock()
		i.dead.Store(true)
		parent.children[(hash>>hashShift)&smapChildrenMask].Store(nil)
		i.mu.Unlock()
		i = parent
	}
	i.mu.Unlock()
	return true
}

func smapCompareAndDeleteEntry[K, V comparable](head *smapEntry[K, V], key K, old V) (*smapEntry[K, V], bool) {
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

func (m *smap[K, V]) find(key K, hash uintptr) (i *smapIndirect[K, V], hashShift uint, slot *atomic.Pointer[smapNode[K, V]], n *smapNode[K, V]) {
	for {
		i = m.root.Load()
		hashShift = smapWordBits
		found := false
		for hashShift != 0 {
			hashShift -= smapChildrenLog2
			slot = &i.children[(hash>>hashShift)&smapChildrenMask]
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

// rangeEntries calls f for each key and value present in the map until f returns false.
func (m *smap[K, V]) rangeEntries(f func(K, V) bool) {
	m.iter(m.root.Load(), f)
}

func (m *smap[K, V]) iter(i *smapIndirect[K, V], yield func(K, V) bool) bool {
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

type smapIndirect[K comparable, V any] struct {
	smapNode[K, V]
	dead     atomic.Bool
	mu       sync.Mutex
	parent   *smapIndirect[K, V]
	children [smapChildren]atomic.Pointer[smapNode[K, V]]
}

func newSmapIndirectNode[K comparable, V any](parent *smapIndirect[K, V]) *smapIndirect[K, V] {
	return &smapIndirect[K, V]{smapNode: smapNode[K, V]{isEntry: false}, parent: parent}
}

func (i *smapIndirect[K, V]) empty() bool {
	for j := range i.children {
		if i.children[j].Load() != nil {
			return false
		}
	}
	return true
}

type smapEntry[K comparable, V any] struct {
	smapNode[K, V]
	overflow atomic.Pointer[smapEntry[K, V]]
	key      K
	value    V
}

func newSmapEntryNode[K comparable, V any](key K, value V) *smapEntry[K, V] {
	return &smapEntry[K, V]{smapNode: smapNode[K, V]{isEntry: true}, key: key, value: value}
}

func (e *smapEntry[K, V]) lookup(key K) (V, bool) {
	for e != nil {
		if e.key == key {
			return e.value, true
		}
		e = e.overflow.Load()
	}
	return *new(V), false
}

func (head *smapEntry[K, V]) swap(key K, new V) (*smapEntry[K, V], bool) {
	if head.key == key {
		e := newSmapEntryNode(key, new)
		if chain := head.overflow.Load(); chain != nil {
			e.overflow.Store(chain)
		}
		return e, true
	}
	i := &head.overflow
	e := i.Load()
	for e != nil {
		if e.key == key {
			eNew := newSmapEntryNode(key, new)
			eNew.overflow.Store(e.overflow.Load())
			i.Store(eNew)
			return head, true
		}
		i = &e.overflow
		e = e.overflow.Load()
	}
	return head, false
}

func (head *smapEntry[K, V]) loadAndDelete(key K) (V, *smapEntry[K, V], bool) {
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

// smapNode is the polymorphic header for an entry or indirect node.
type smapNode[K comparable, V any] struct {
	isEntry bool
}

func (n *smapNode[K, V]) entry() *smapEntry[K, V] {
	return (*smapEntry[K, V])(unsafe.Pointer(n))
}

func (n *smapNode[K, V]) indirect() *smapIndirect[K, V] {
	return (*smapIndirect[K, V])(unsafe.Pointer(n))
}
