package dispatch

// RingBuffer stores a bounded FIFO sequence of typed items.
type RingBuffer[T any] struct {
	cap   int
	items []T
}

// NewRingBuffer creates a RingBuffer with capacity cap.
func NewRingBuffer[T any](cap int) *RingBuffer[T] {
	if cap <= 0 {
		cap = 1
	}
	return &RingBuffer[T]{cap: cap}
}

// Push appends item to the ring buffer, evicting the oldest entry if full.
func (r *RingBuffer[T]) Push(item T) {
	if len(r.items) >= r.cap {
		r.items = r.items[1:]
	}
	r.items = append(r.items, item)
}

// Len returns the number of stored items.
func (r *RingBuffer[T]) Len() int {
	return len(r.items)
}

// Header is a minimal block header record.
type Header struct {
	Number uint64
	Hash   string
}

// TxHash identifies a transaction.
type TxHash [32]byte

// HeaderQueue buffers incoming headers.
type HeaderQueue struct {
	buf *RingBuffer[*Header]
}

// NewHeaderQueue constructs a HeaderQueue.
func NewHeaderQueue(cap int) *HeaderQueue {
	return &HeaderQueue{buf: NewRingBuffer[*Header](cap)}
}

// Append records a header into the underlying generic RingBuffer.
func (q *HeaderQueue) Append(h *Header) {
	q.buf.Push(h)
}

// HashCache buffers recent transaction hashes.
type HashCache struct {
	buf *RingBuffer[TxHash]
}

// NewHashCache constructs a HashCache.
func NewHashCache(cap int) *HashCache {
	return &HashCache{buf: NewRingBuffer[TxHash](cap)}
}

// Record stores a transaction hash into the underlying generic RingBuffer.
func (c *HashCache) Record(h TxHash) {
	c.buf.Push(h)
}
