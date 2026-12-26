package terminals

import (
	"context"
	"errors"
	"io"
	"sync"
)

var ErrOffsetUnavailable = errors.New("output offset is no longer available")

const FrameLimit = 32 * 1024
const BufferLimit = 8 * 1024 * 1024
const WindowLimit = 256 * 1024
const initialRingCapacity = 4 * 1024
const shrinkThreshold = 256 * 1024
const shrinkTarget = 64 * 1024

type Chunk struct {
	Offset uint64
	Data   []byte
}

// Stream is a bounded, O(1) ring-buffered byte stream.
//
// Locking order (strictly enforced to prevent deadlocks):
//
//	obsMu -> mu
//
// obsMu serializes producer observation (feeding the headless VT screen) and
// atomic snapshot capture without ever blocking Next() or Ack(), which only
// acquire mu for microsecond-scale memory copies.
type Stream struct {
	obsMu    sync.Mutex
	mu       sync.Mutex
	buf      []byte
	head     int
	used     int
	base     uint64
	next     uint64
	limit    int
	attached bool
	closed   bool
	changed  chan struct{}
}

// NewStream creates a bounded byte stream. By default attached is true so
// standalone callers keep strict backpressure until SetAttached(false) is set.
func NewStream(limit int) *Stream {
	if limit < 1 {
		limit = 1
	}
	return &Stream{limit: limit, attached: true, changed: make(chan struct{})}
}

func (stream *Stream) signalLocked() {
	close(stream.changed)
	stream.changed = make(chan struct{})
}

func (stream *Stream) ensureCapacityLocked(need int) {
	if need > stream.limit {
		need = stream.limit
	}
	if len(stream.buf) >= need {
		return
	}
	capacity := len(stream.buf) * 2
	if capacity < initialRingCapacity {
		capacity = initialRingCapacity
	}
	if capacity < need {
		capacity = need
	}
	if capacity > stream.limit {
		capacity = stream.limit
	}
	grown := make([]byte, capacity)
	if stream.used > 0 {
		first := min(stream.used, len(stream.buf)-stream.head)
		copy(grown, stream.buf[stream.head:stream.head+first])
		if first < stream.used {
			copy(grown[first:], stream.buf[:stream.used-first])
		}
	}
	stream.buf = grown
	stream.head = 0
}

func (stream *Stream) maybeShrinkLocked() {
	if stream.used != 0 {
		return
	}
	stream.head = 0
	if stream.closed {
		stream.buf = nil
		return
	}
	if len(stream.buf) > shrinkThreshold {
		stream.buf = make([]byte, min(shrinkTarget, stream.limit))
	}
}

func (stream *Stream) dropOldestLocked(count int) {
	if count <= 0 {
		return
	}
	if count >= stream.used {
		stream.base += uint64(stream.used)
		stream.head = 0
		stream.used = 0
		return
	}
	stream.head = (stream.head + count) % len(stream.buf)
	stream.used -= count
	stream.base += uint64(count)
}

func (stream *Stream) writeBytesLocked(piece []byte) {
	length := len(piece)
	if length == 0 {
		return
	}
	if length > stream.limit {
		// Unattached huge single write: keep only the tail within limit.
		skip := length - stream.limit
		piece = piece[skip:]
		stream.base = stream.next + uint64(skip)
		stream.next += uint64(skip)
		stream.head = 0
		stream.used = 0
		length = len(piece)
	} else if stream.used+length > stream.limit {
		stream.dropOldestLocked(stream.used + length - stream.limit)
	}
	stream.ensureCapacityLocked(stream.used + length)
	tail := (stream.head + stream.used) % len(stream.buf)
	first := min(length, len(stream.buf)-tail)
	copy(stream.buf[tail:tail+first], piece[:first])
	if first < length {
		copy(stream.buf[:length-first], piece[first:])
	}
	stream.used += length
	stream.next += uint64(length)
}

// SetAttached controls whether Append applies backpressure. When no browser
// is attached, Append still retains recent bytes up to stream.limit (so brief
// offset-based reconnects keep zero gap) and only drops old bytes once full so
// remote output never blocks while the backend VT screen stays current.
func (stream *Stream) SetAttached(attached bool) {
	stream.mu.Lock()
	stream.attached = attached
	if !attached {
		stream.maybeShrinkLocked()
	}
	stream.signalLocked()
	stream.mu.Unlock()
}

// AttachAt atomically validates offset, discards acknowledged bytes up to
// offset, and enables attached backpressure under obsMu -> mu so no in-flight
// AppendObserved can evict bytes past offset during attachment.
func (stream *Stream) AttachAt(offset uint64) error {
	stream.obsMu.Lock()
	defer stream.obsMu.Unlock()
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if offset < stream.base || offset > stream.next {
		return ErrOffsetUnavailable
	}
	drop := int(offset - stream.base)
	if drop > 0 {
		stream.dropOldestLocked(drop)
	}
	stream.maybeShrinkLocked()
	if !stream.closed {
		stream.attached = true
	}
	stream.signalLocked()
	return nil
}

// ResetToAndAttach marks the stream attached at the current next offset,
// discarding any buffered bytes prior to it, and calls capture while holding
// obsMu and mu so the snapshot offset and future live bytes align with zero
// gap or duplication.
func (stream *Stream) ResetToAndAttach(capture func(offset uint64)) error {
	return stream.ResetToAndAttachTail(func(offset, _ uint64, _ bool) uint64 {
		if capture != nil {
			capture(offset)
		}
		return 0
	})
}

// ResetToAndAttachTail is like ResetToAndAttach, but passes availableTail
// (uint64(stream.used)) into capture so the caller can decide whether an
// incomplete UTF-8/ANSI tail is still buffered and can be replayed intact
// after the snapshot. The invariant snapshotOffset == stream.base always holds.
func (stream *Stream) ResetToAndAttachTail(capture func(offset, availableTail uint64, closed bool) (keepTail uint64)) error {
	stream.obsMu.Lock()
	defer stream.obsMu.Unlock()
	stream.mu.Lock()
	defer stream.mu.Unlock()

	availableTail := uint64(stream.used)
	var keepTail uint64
	if capture != nil {
		keepTail = capture(stream.next, availableTail, stream.closed)
	}
	if stream.closed {
		keepTail = 0
	}
	if keepTail > availableTail {
		keepTail = availableTail
	}
	drop := stream.used - int(keepTail)
	if drop > 0 {
		stream.dropOldestLocked(drop)
	}
	if stream.used == 0 {
		stream.base = stream.next
		stream.head = 0
		stream.maybeShrinkLocked()
	}
	if !stream.closed {
		stream.attached = true
	}
	stream.signalLocked()
	return nil
}

// Append writes data into the stream without an observer.
func (stream *Stream) Append(ctx context.Context, data []byte) error {
	return stream.AppendObserved(ctx, data, nil)
}

// AppendObserved writes data into the stream and invokes observe (if non-nil)
// for each committed slice in exact offset order. observe runs under obsMu
// without holding mu, so WebSocket reads (Next) and ACKs never block on VT
// emulation, while ResetToAndAttachTail remains strictly atomic.
func (stream *Stream) AppendObserved(ctx context.Context, data []byte, observe func([]byte)) error {
	for len(data) > 0 {
		length := min(len(data), FrameLimit, stream.limit)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Wait for buffer capacity without holding obsMu so snapshot capture
			// cannot stall behind a backpressured producer.
			stream.mu.Lock()
			if stream.closed {
				stream.mu.Unlock()
				return io.ErrClosedPipe
			}
			if stream.attached && stream.used+length > stream.limit {
				changed := stream.changed
				stream.mu.Unlock()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-changed:
					continue
				}
			}
			stream.mu.Unlock()

			stream.obsMu.Lock()
			stream.mu.Lock()
			if stream.closed {
				stream.mu.Unlock()
				stream.obsMu.Unlock()
				return io.ErrClosedPipe
			}
			if stream.attached && stream.used+length > stream.limit {
				stream.mu.Unlock()
				stream.obsMu.Unlock()
				continue
			}
			stream.mu.Unlock()

			piece := data[:length]
			if observe != nil {
				observe(piece)
			}

			stream.mu.Lock()
			if stream.closed {
				stream.mu.Unlock()
				stream.obsMu.Unlock()
				return io.ErrClosedPipe
			}
			stream.writeBytesLocked(piece)
			stream.signalLocked()
			stream.mu.Unlock()
			stream.obsMu.Unlock()
			break
		}
		data = data[length:]
	}
	return nil
}

// Next returns up to FrameLimit contiguous bytes starting at offset, coalescing
// many small writes into a single WebSocket-sized chunk in O(1) time.
func (stream *Stream) Next(ctx context.Context, offset uint64) (Chunk, error) {
	for {
		stream.mu.Lock()
		if offset < stream.base || offset > stream.next {
			stream.mu.Unlock()
			return Chunk{}, ErrOffsetUnavailable
		}
		if offset < stream.next {
			available := int(stream.next - offset)
			size := min(available, FrameLimit)
			start := (stream.head + int(offset-stream.base)) % len(stream.buf)
			out := make([]byte, size)
			first := min(size, len(stream.buf)-start)
			copy(out, stream.buf[start:start+first])
			if first < size {
				copy(out[first:], stream.buf[:size-first])
			}
			stream.mu.Unlock()
			return Chunk{Offset: offset, Data: out}, nil
		}
		if stream.closed {
			stream.mu.Unlock()
			return Chunk{}, io.EOF
		}
		changed := stream.changed
		stream.mu.Unlock()
		select {
		case <-ctx.Done():
			return Chunk{}, ctx.Err()
		case <-changed:
		}
	}
}

func (stream *Stream) Ack(offset uint64) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if offset < stream.base || offset > stream.next {
		return ErrOffsetUnavailable
	}
	drop := int(offset - stream.base)
	if drop > 0 {
		stream.dropOldestLocked(drop)
		stream.maybeShrinkLocked()
		stream.signalLocked()
	}
	return nil
}

func (stream *Stream) Closed() bool {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.closed
}

func (stream *Stream) Close() {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if !stream.closed {
		stream.closed = true
		stream.maybeShrinkLocked()
		stream.signalLocked()
	}
}
