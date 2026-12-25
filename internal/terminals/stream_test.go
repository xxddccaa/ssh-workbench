package terminals

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamPreservesEveryUTF8Split(test *testing.T) {
	content := []byte("中文😀e\u0301\x1b[31m颜色\x1b[0m\r\n")
	for split := 1; split < len(content); split++ {
		stream := NewStream(1024)
		ctx := context.Background()
		if err := stream.Append(ctx, content[:split]); err != nil {
			test.Fatal(err)
		}
		if err := stream.Append(ctx, content[split:]); err != nil {
			test.Fatal(err)
		}
		stream.Close()
		var output []byte
		var offset uint64
		for {
			chunk, err := stream.Next(ctx, offset)
			if err == io.EOF {
				break
			}
			if err != nil {
				test.Fatal(err)
			}
			output = append(output, chunk.Data...)
			offset += uint64(len(chunk.Data))
			if err := stream.Ack(offset); err != nil {
				test.Fatal(err)
			}
		}
		if !bytes.Equal(output, content) {
			test.Fatalf("split %d changed bytes: %q", split, output)
		}
	}
}

func TestStreamBackpressureAndCancellation(test *testing.T) {
	stream := NewStream(8)
	if err := stream.Append(context.Background(), []byte("12345678")); err != nil {
		test.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := stream.Append(ctx, []byte("9")); !errors.Is(err, context.DeadlineExceeded) {
		test.Fatalf("expected bounded backpressure, got %v", err)
	}
	if err := stream.Ack(4); err != nil {
		test.Fatal(err)
	}
	if err := stream.Append(context.Background(), []byte("90")); err != nil {
		test.Fatal(err)
	}
	chunk, err := stream.Next(context.Background(), 4)
	if err != nil || string(chunk.Data) != "567890" {
		test.Fatalf("resume mismatch: %q %v", chunk.Data, err)
	}
	if err := stream.Ack(11); !errors.Is(err, ErrOffsetUnavailable) {
		test.Fatalf("accepted future ACK: %v", err)
	}
	if _, err := stream.Next(context.Background(), 3); !errors.Is(err, ErrOffsetUnavailable) {
		test.Fatalf("accepted discarded history: %v", err)
	}
}

func TestClosingStreamUnblocksProducer(test *testing.T) {
	stream := NewStream(1)
	if err := stream.Append(context.Background(), []byte("x")); err != nil {
		test.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- stream.Append(context.Background(), []byte("y")) }()
	stream.Close()
	select {
	case err := <-finished:
		if !errors.Is(err, io.ErrClosedPipe) {
			test.Fatal(err)
		}
	case <-time.After(time.Second):
		test.Fatal("producer leaked")
	}
}

func TestStreamCoalescesSmallWritesAndWrapsRing(test *testing.T) {
	stream := NewStream(64 * 1024)
	ctx := context.Background()
	const writes = 400
	line := bytes.Repeat([]byte("a"), 100) // 40,000 bytes total < 64 KiB
	for i := 0; i < writes; i++ {
		if err := stream.Append(ctx, line); err != nil {
			test.Fatal(err)
		}
	}
	// Coalesced Next() should deliver a full 32 KiB frame in one call instead of 327 tiny chunks.
	first, err := stream.Next(ctx, 0)
	if err != nil {
		test.Fatal(err)
	}
	if len(first.Data) != FrameLimit {
		test.Fatalf("expected coalesced %d-byte frame, got %d", FrameLimit, len(first.Data))
	}
	if err := stream.Ack(uint64(len(first.Data))); err != nil {
		test.Fatal(err)
	}
	// Wrap around the ring buffer with another 40,000 bytes.
	for i := 0; i < writes; i++ {
		if err := stream.Append(ctx, line); err != nil {
			test.Fatal(err)
		}
	}
	stream.Close()
	offset := uint64(len(first.Data))
	received := len(first.Data)
	for {
		chunk, err := stream.Next(ctx, offset)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			test.Fatal(err)
		}
		received += len(chunk.Data)
		offset += uint64(len(chunk.Data))
		if err := stream.Ack(offset); err != nil {
			test.Fatal(err)
		}
	}
	if received != 2*writes*len(line) {
		test.Fatalf("ring wrap lost bytes: got %d, want %d", received, 2*writes*len(line))
	}
}

func checkStreamInvariants(stream *Stream) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.next-stream.base != uint64(stream.used) {
		return errors.New("stream invariant violated: next - base != used")
	}
	if stream.used == 0 && stream.head != 0 {
		return errors.New("stream invariant violated: head != 0 when empty")
	}
	if stream.used > 0 && len(stream.buf) == 0 {
		return errors.New("stream invariant violated: empty buf when non-empty")
	}
	return nil
}

func assertStreamInvariants(test *testing.T, stream *Stream) {
	test.Helper()
	if err := checkStreamInvariants(stream); err != nil {
		test.Fatal(err)
	}
}

func TestStreamShrinksOnAckDrain(test *testing.T) {
	stream := NewStream(BufferLimit)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("x"), 512*1024)
	if err := stream.Append(ctx, payload); err != nil {
		test.Fatal(err)
	}
	stream.mu.Lock()
	grownCap := len(stream.buf)
	stream.mu.Unlock()
	if grownCap <= shrinkThreshold {
		test.Fatalf("expected ring buffer > %d after 512 KiB write, got %d", shrinkThreshold, grownCap)
	}

	var received []byte
	var offset uint64
	for offset < uint64(len(payload)) {
		chunk, err := stream.Next(ctx, offset)
		if err != nil {
			test.Fatal(err)
		}
		received = append(received, chunk.Data...)
		offset += uint64(len(chunk.Data))
		if err := stream.Ack(offset); err != nil {
			test.Fatal(err)
		}
		if offset < uint64(len(payload)) {
			stream.mu.Lock()
			bufLen := len(stream.buf)
			stream.mu.Unlock()
			if bufLen != grownCap {
				test.Fatalf("expected ring buffer to stay %d while non-empty, got %d", grownCap, bufLen)
			}
		}
	}
	if !bytes.Equal(received, payload) {
		test.Fatal("drained payload mismatch")
	}
	stream.mu.Lock()
	shrunkLen := len(stream.buf)
	head := stream.head
	used := stream.used
	stream.mu.Unlock()
	if used != 0 || head != 0 || shrunkLen != shrinkTarget {
		test.Fatalf("expected shrunk idle ring (used=0, head=0, len=%d), got used=%d head=%d len=%d", shrinkTarget, used, head, shrunkLen)
	}
	assertStreamInvariants(test, stream)

	// Confirm the stream still works cleanly after shrinking.
	followUp := []byte("after-shrink")
	if err := stream.Append(ctx, followUp); err != nil {
		test.Fatal(err)
	}
	chunk, err := stream.Next(ctx, offset)
	if err != nil || !bytes.Equal(chunk.Data, followUp) {
		test.Fatalf("follow-up mismatch: %q %v", chunk.Data, err)
	}
}

func TestStreamShrinksOnDetachResetAndAttachAt(test *testing.T) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("z"), 512*1024)

	test.Run("SetAttachedFalse", func(test *testing.T) {
		stream := NewStream(BufferLimit)
		if err := stream.Append(ctx, payload); err != nil {
			test.Fatal(err)
		}
		// Detach with unread bytes must not drop data or shrink.
		stream.SetAttached(false)
		stream.mu.Lock()
		used := stream.used
		bufLen := len(stream.buf)
		stream.mu.Unlock()
		if used != len(payload) || bufLen <= shrinkThreshold {
			test.Fatalf("detach with unread bytes altered buffer: used=%d len=%d", used, bufLen)
		}
		// Detach when idle and empty must shrink >256 KiB back to 64 KiB.
		stream.mu.Lock()
		stream.base = stream.next
		stream.used = 0
		stream.head = 0
		stream.mu.Unlock()
		stream.SetAttached(false)
		stream.mu.Lock()
		bufLen = len(stream.buf)
		head := stream.head
		stream.mu.Unlock()
		if bufLen != shrinkTarget || head != 0 {
			test.Fatalf("expected idle detach to shrink to %d (head=0), got len=%d head=%d", shrinkTarget, bufLen, head)
		}
		assertStreamInvariants(test, stream)
	})

	test.Run("ResetToAndAttachTail", func(test *testing.T) {
		stream := NewStream(BufferLimit)
		if err := stream.Append(ctx, payload); err != nil {
			test.Fatal(err)
		}
		// Keeping a small tail preserves data and waits to shrink until empty.
		if err := stream.ResetToAndAttachTail(func(offset, availableTail uint64, closed bool) uint64 {
			if closed || availableTail != uint64(len(payload)) {
				test.Fatalf("unexpected capture state: closed=%v availableTail=%d", closed, availableTail)
			}
			return 16
		}); err != nil {
			test.Fatal(err)
		}
		stream.mu.Lock()
		used := stream.used
		bufLen := len(stream.buf)
		stream.mu.Unlock()
		if used != 16 || bufLen <= shrinkThreshold {
			test.Fatalf("expected non-empty tail to defer shrink: used=%d len=%d", used, bufLen)
		}
		// keepTail == 0 drains completely and shrinks to 64 KiB.
		if err := stream.ResetToAndAttachTail(func(offset, availableTail uint64, closed bool) uint64 {
			return 0
		}); err != nil {
			test.Fatal(err)
		}
		stream.mu.Lock()
		used = stream.used
		bufLen = len(stream.buf)
		head := stream.head
		base := stream.base
		next := stream.next
		stream.mu.Unlock()
		if used != 0 || head != 0 || base != next || bufLen != shrinkTarget {
			test.Fatalf("expected reset to shrink to %d (used=0 head=0 base=next), got used=%d head=%d base=%d next=%d len=%d", shrinkTarget, used, head, base, next, bufLen)
		}
		assertStreamInvariants(test, stream)
	})

	test.Run("AttachAtDrain", func(test *testing.T) {
		stream := NewStream(BufferLimit)
		if err := stream.Append(ctx, payload); err != nil {
			test.Fatal(err)
		}
		if err := stream.AttachAt(uint64(len(payload))); err != nil {
			test.Fatal(err)
		}
		stream.mu.Lock()
		used := stream.used
		bufLen := len(stream.buf)
		head := stream.head
		stream.mu.Unlock()
		if used != 0 || head != 0 || bufLen != shrinkTarget {
			test.Fatalf("expected AttachAt drain to shrink to %d (used=0 head=0), got used=%d head=%d len=%d", shrinkTarget, used, head, bufLen)
		}
		assertStreamInvariants(test, stream)
	})
}

func TestStreamCloseReleasesBuffer(test *testing.T) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("c"), 512*1024)

	test.Run("CloseWhenDrained", func(test *testing.T) {
		stream := NewStream(BufferLimit)
		if err := stream.Append(ctx, payload); err != nil {
			test.Fatal(err)
		}
		if err := stream.Ack(uint64(len(payload))); err != nil {
			test.Fatal(err)
		}
		stream.Close()
		stream.mu.Lock()
		buf := stream.buf
		head := stream.head
		stream.mu.Unlock()
		if buf != nil || head != 0 {
			test.Fatalf("expected nil buf and head=0 on drained Close, got len=%d head=%d", len(buf), head)
		}
		if _, err := stream.Next(ctx, uint64(len(payload))); !errors.Is(err, io.EOF) {
			test.Fatalf("expected io.EOF after Close, got %v", err)
		}
	})

	test.Run("CloseWithUnreadDataThenAck", func(test *testing.T) {
		stream := NewStream(BufferLimit)
		if err := stream.Append(ctx, payload); err != nil {
			test.Fatal(err)
		}
		stream.Close()
		stream.mu.Lock()
		bufBeforeRead := stream.buf
		stream.mu.Unlock()
		if bufBeforeRead == nil {
			test.Fatal("expected Close with unread data to retain buffer")
		}
		var received []byte
		var offset uint64
		for {
			chunk, err := stream.Next(ctx, offset)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				test.Fatal(err)
			}
			received = append(received, chunk.Data...)
			offset += uint64(len(chunk.Data))
			if err := stream.Ack(offset); err != nil {
				test.Fatal(err)
			}
			if offset < uint64(len(payload)) {
				stream.mu.Lock()
				buf := stream.buf
				stream.mu.Unlock()
				if buf == nil {
					test.Fatalf("buffer freed early at offset %d/%d", offset, len(payload))
				}
			}
		}
		if !bytes.Equal(received, payload) {
			test.Fatal("unread data after Close did not match")
		}
		stream.mu.Lock()
		bufAfterDrain := stream.buf
		head := stream.head
		stream.mu.Unlock()
		if bufAfterDrain != nil || head != 0 {
			test.Fatalf("expected nil buf and head=0 after draining closed stream, got len=%d head=%d", len(bufAfterDrain), head)
		}
		assertStreamInvariants(test, stream)
	})

	test.Run("CloseWithUnreadDataThenReset", func(test *testing.T) {
		stream := NewStream(BufferLimit)
		if err := stream.Append(ctx, payload); err != nil {
			test.Fatal(err)
		}
		stream.Close()
		if err := stream.ResetToAndAttachTail(func(offset, availableTail uint64, closed bool) uint64 {
			if !closed {
				test.Fatal("expected closed=true in ResetToAndAttachTail")
			}
			return 32 // closed stream must force keepTail=0 and release buffer
		}); err != nil {
			test.Fatal(err)
		}
		stream.mu.Lock()
		buf := stream.buf
		head := stream.head
		used := stream.used
		stream.mu.Unlock()
		if buf != nil || head != 0 || used != 0 {
			test.Fatalf("expected nil buf, head=0, used=0 after reset on closed stream, got len=%d head=%d used=%d", len(buf), head, used)
		}
		assertStreamInvariants(test, stream)
	})
}

func TestStreamConcurrentShrinkAndOperationsRace(test *testing.T) {
	test.Run("ZeroByteLossAcrossBurstsAndDetach", func(test *testing.T) {
		const (
			bursts    = 4
			burstSize = 300 * 1024
		)
		stream := NewStream(4 * 1024 * 1024) // exceeds total bytes so concurrent detach cannot drop
		ctx := context.Background()
		expected := make([]byte, bursts*burstSize)
		for i := range expected {
			expected[i] = byte(i*31 + 7)
		}

		stopToggle := make(chan struct{})
		var toggleWG sync.WaitGroup
		toggleWG.Add(1)
		go func() {
			defer toggleWG.Done()
			attached := true
			for {
				select {
				case <-stopToggle:
					return
				default:
					attached = !attached
					stream.SetAttached(attached)
				}
			}
		}()

		var received []byte
		var offset uint64
		for b := 0; b < bursts; b++ {
			start := b * burstSize
			end := start + burstSize
			if err := stream.Append(ctx, expected[start:end]); err != nil {
				close(stopToggle)
				toggleWG.Wait()
				test.Fatal(err)
			}
			stream.mu.Lock()
			grownLen := len(stream.buf)
			stream.mu.Unlock()
			if grownLen <= shrinkThreshold {
				close(stopToggle)
				toggleWG.Wait()
				test.Fatalf("burst %d expected buffer > %d before drain, got %d", b, shrinkThreshold, grownLen)
			}

			for offset < uint64(end) {
				chunk, err := stream.Next(ctx, offset)
				if err != nil {
					close(stopToggle)
					toggleWG.Wait()
					test.Fatal(err)
				}
				received = append(received, chunk.Data...)
				offset += uint64(len(chunk.Data))
				if err := stream.Ack(offset); err != nil {
					close(stopToggle)
					toggleWG.Wait()
					test.Fatal(err)
				}
			}
			stream.mu.Lock()
			bufLen := len(stream.buf)
			stream.mu.Unlock()
			if bufLen != shrinkTarget {
				close(stopToggle)
				toggleWG.Wait()
				test.Fatalf("burst %d drained but buffer len=%d, want %d", b, bufLen, shrinkTarget)
			}
			assertStreamInvariants(test, stream)
		}
		close(stopToggle)
		toggleWG.Wait()
		stream.Close()
		stream.mu.Lock()
		buf := stream.buf
		head := stream.head
		stream.mu.Unlock()
		if buf != nil || head != 0 {
			test.Fatalf("expected nil buf and head=0 after Close, got len=%d head=%d", len(buf), head)
		}
		if !bytes.Equal(received, expected) {
			test.Fatalf("byte loss or corruption across bursts: got %d bytes, want %d", len(received), len(expected))
		}
	})

	test.Run("ConcurrentAppendNextAckDetachReset", func(test *testing.T) {
		stream := NewStream(512 * 1024)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var stop atomic.Bool
		resetCh := make(chan uint64, 16)
		var wg sync.WaitGroup

		// Producer
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := bytes.Repeat([]byte("r"), 16*1024)
			for i := 0; i < 64 && !stop.Load(); i++ {
				if err := stream.Append(ctx, payload); err != nil {
					return
				}
			}
			stream.Close()
		}()

		// Detach/attach toggle
		wg.Add(1)
		go func() {
			defer wg.Done()
			attached := true
			for i := 0; i < 200 && !stop.Load(); i++ {
				attached = !attached
				stream.SetAttached(attached)
			}
		}()

		// ResetToAndAttachTail goroutine (alternates keepTail=0 and small tail)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40 && !stop.Load(); i++ {
				var target uint64
				if err := stream.ResetToAndAttachTail(func(end, available uint64, closed bool) uint64 {
					var keep uint64
					if i%2 == 1 && !closed {
						keep = min(available, 64)
					}
					target = end - keep
					return keep
				}); err != nil {
					test.Error(err)
					return
				}
				select {
				case resetCh <- target:
				default:
				}
				if err := checkStreamInvariants(stream); err != nil {
					test.Error(err)
					cancel()
					return
				}
			}
		}()

		// Consumer
		wg.Add(1)
		go func() {
			defer wg.Done()
			var offset uint64
			for {
				select {
				case nextOffset := <-resetCh:
					if nextOffset > offset {
						offset = nextOffset
					}
				default:
				}
				chunk, err := stream.Next(ctx, offset)
				if errors.Is(err, io.EOF) {
					return
				}
				if errors.Is(err, ErrOffsetUnavailable) {
					stream.mu.Lock()
					offset = stream.base
					stream.mu.Unlock()
					continue
				}
				if err != nil {
					return
				}
				offset += uint64(len(chunk.Data))
				if err := stream.Ack(offset); err != nil && !errors.Is(err, ErrOffsetUnavailable) {
					test.Error(err)
					return
				}
			}
		}()

		wg.Wait()
		stop.Store(true)
		stream.Close()
		if err := stream.ResetToAndAttachTail(func(_, _ uint64, _ bool) uint64 { return 0 }); err != nil {
			test.Fatal(err)
		}
		stream.mu.Lock()
		buf := stream.buf
		head := stream.head
		used := stream.used
		stream.mu.Unlock()
		if buf != nil || head != 0 || used != 0 {
			test.Fatalf("expected nil buf, head=0, used=0 after final close+reset, got len=%d head=%d used=%d", len(buf), head, used)
		}
		assertStreamInvariants(test, stream)
	})
}
