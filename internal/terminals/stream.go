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

type Chunk struct {
	Offset uint64
	Data   []byte
}

type Stream struct {
	mu       sync.Mutex
	chunks   []Chunk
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
	return &Stream{limit: limit, attached: true, changed: make(chan struct{})}
}

func (stream *Stream) signalLocked() {
	close(stream.changed)
	stream.changed = make(chan struct{})
}

// SetAttached controls whether Append applies backpressure. When no browser
// is attached, Append still retains recent bytes up to stream.limit (so brief
// offset-based reconnects keep zero gap) and only drops old bytes once full so
// remote output never blocks while the backend VT screen stays current.
func (stream *Stream) SetAttached(attached bool) {
	stream.mu.Lock()
	stream.attached = attached
	stream.signalLocked()
	stream.mu.Unlock()
}

// ResetToAndAttach marks the stream attached at the current next offset,
// discarding any buffered bytes prior to it, and calls capture while holding
// stream.mu so the snapshot offset and future live bytes align with zero gap
// or duplication. It still captures when the stream has already closed (for
// example, a shell that exited while the browser tab was closed) so the final
// screen and exit status can be shown.
func (stream *Stream) ResetToAndAttach(capture func(offset uint64)) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	offset := stream.next
	stream.chunks = nil
	stream.base = offset
	if !stream.closed {
		stream.attached = true
	}
	if capture != nil {
		capture(offset)
	}
	stream.signalLocked()
	return nil
}

// Append writes data into the stream and invokes observe (if non-nil) for each
// committed slice in exact offset order. observe is called under stream.mu so
// a concurrent ResetToAndAttach always observes the exact bytes up to offset.
func (stream *Stream) Append(ctx context.Context, data []byte) error {
	return stream.AppendObserved(ctx, data, nil)
}

func (stream *Stream) AppendObserved(ctx context.Context, data []byte, observe func([]byte)) error {
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		length := min(len(data), FrameLimit, stream.limit)
		stream.mu.Lock()
		if stream.closed {
			stream.mu.Unlock()
			return io.ErrClosedPipe
		}
		if !stream.attached {
			piece := data[:length]
			if observe != nil {
				observe(piece)
			}
			need := uint64(length)
			for stream.next-stream.base+need > uint64(stream.limit) && len(stream.chunks) > 0 {
				dropped := stream.chunks[0]
				stream.chunks[0] = Chunk{}
				stream.chunks = stream.chunks[1:]
				stream.base = dropped.Offset + uint64(len(dropped.Data))
			}
			if need <= uint64(stream.limit) {
				stream.chunks = append(stream.chunks, Chunk{Offset: stream.next, Data: append([]byte(nil), piece...)})
				stream.next += need
			} else {
				stream.chunks = nil
				stream.next += need
				stream.base = stream.next
			}
			stream.signalLocked()
			stream.mu.Unlock()
			data = data[length:]
			continue
		}
		if stream.next-stream.base+uint64(length) <= uint64(stream.limit) {
			piece := data[:length]
			if observe != nil {
				observe(piece)
			}
			stream.chunks = append(stream.chunks, Chunk{Offset: stream.next, Data: append([]byte(nil), piece...)})
			stream.next += uint64(length)
			stream.signalLocked()
			stream.mu.Unlock()
			data = data[length:]
			continue
		}
		changed := stream.changed
		stream.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
	return nil
}

func (stream *Stream) Next(ctx context.Context, offset uint64) (Chunk, error) {
	for {
		stream.mu.Lock()
		if offset < stream.base || offset > stream.next {
			stream.mu.Unlock()
			return Chunk{}, ErrOffsetUnavailable
		}
		for _, chunk := range stream.chunks {
			end := chunk.Offset + uint64(len(chunk.Data))
			if offset >= chunk.Offset && offset < end {
				result := Chunk{Offset: offset, Data: chunk.Data[offset-chunk.Offset:]}
				stream.mu.Unlock()
				return result, nil
			}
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
	for len(stream.chunks) > 0 {
		chunk := stream.chunks[0]
		end := chunk.Offset + uint64(len(chunk.Data))
		if end > offset {
			if offset > chunk.Offset {
				stream.chunks[0] = Chunk{Offset: offset, Data: chunk.Data[offset-chunk.Offset:]}
			}
			break
		}
		stream.chunks[0] = Chunk{}
		stream.chunks = stream.chunks[1:]
	}
	stream.base = offset
	stream.signalLocked()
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
		stream.signalLocked()
	}
}
