package wsev

type entry struct {
	key   int64
	value *Conn
}

type heap []entry

func (h *heap) push(key int64, value *Conn) {
	current := len(*h)
	value.heapindex.Store(int32(current))

	*h = append(*h, entry{
		key:   key,
		value: value,
	})

	h.up(current)
}

func (h *heap) delete(value *Conn) {
	current := int(value.heapindex.Load())
	if current < 0 {
		return
	}

	last := len(*h) - 1

	h.swap(current, last)
	(*h)[last] = entry{}
	*h = (*h)[:last]

	if current < last {
		h.up(current)
		h.down(current)
	}

	value.heapindex.Store(HeapRemoved)
}

func (h *heap) up(current int) {
	for current > 0 {
		parent := parentIndex(current)

		if (*h)[parent].key <= (*h)[current].key {
			return
		}

		h.swap(current, parent)
		current = parent
	}
}

func (h *heap) down(current int) {
	for h.hasLeftChild(current) {
		smallest := leftChildIndex(current)

		if h.hasRightChild(current) && (*h)[rightChildIndex(current)].key < (*h)[smallest].key {
			smallest = rightChildIndex(current)
		}

		if (*h)[current].key <= (*h)[smallest].key {
			return
		}

		h.swap(current, smallest)
		current = smallest
	}
}

func (h *heap) increase(value *Conn, key int64) {
	current := int(value.heapindex.Load())

	if current < 0 {
		return
	}

	old := (*h)[current].key
	if key == old {
		return
	}

	(*h)[current].key = key
	if key < old {
		h.up(current)
	} else {
		h.down(current)
	}
}

func (h *heap) pop() *Conn {
	if h.isEmpty() {
		return nil
	}

	last := len(*h) - 1
	value := (*h)[0].value

	if last > 0 {
		(*h)[0] = (*h)[last]
		(*h)[0].value.heapindex.Store(0)
	}

	(*h)[last] = entry{}
	*h = (*h)[:last]

	if last > 1 {
		h.down(0)
	}

	value.heapindex.Store(HeapRemoved)

	return value
}

func (h *heap) popIf(cond int64) *Conn {
	if h.isEmpty() || (*h)[0].key > cond {
		return nil
	}

	return h.pop()
}

func (h *heap) swap(a, b int) {
	// swap the index values on the connection
	(*h)[a].value.heapindex.Store(int32(b))
	(*h)[b].value.heapindex.Store(int32(a))

	(*h)[a], (*h)[b] = (*h)[b], (*h)[a]
}

func (h *heap) isEmpty() bool {
	return len(*h) < 1
}

func (h *heap) hasLeftChild(index int) bool {
	return leftChildIndex(index) < len(*h)
}

func (h *heap) hasRightChild(index int) bool {
	return rightChildIndex(index) < len(*h)
}

func leftChildIndex(index int) int {
	return (index * 2) + 1
}

func rightChildIndex(index int) int {
	return (index * 2) + 2
}

func parentIndex(index int) int {
	return (index - 1) / 2
}
