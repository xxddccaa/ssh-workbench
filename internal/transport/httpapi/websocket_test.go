package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"sshworkbench/internal/terminals"
)

type stubWSWriter struct {
	writeFn func(ctx context.Context, messageType websocket.MessageType, data []byte) error
}

func (writer stubWSWriter) Write(ctx context.Context, messageType websocket.MessageType, data []byte) error {
	return writer.writeFn(ctx, messageType, data)
}

func TestWebSocketEncodeDataFrameReusesBuffer(test *testing.T) {
	frameBuf := make([]byte, 0, wsFrameHeaderSize+terminals.FrameLimit)
	baseBuf := frameBuf[:1]
	basePtr := &baseBuf[0]

	cases := []struct {
		offset uint64
		data   []byte
	}{
		{offset: 0, data: []byte("a")},
		{offset: 42, data: bytes.Repeat([]byte("b"), 1234)},
		{offset: uint64(1)<<40 + 7, data: bytes.Repeat([]byte("c"), terminals.FrameLimit)},
		{offset: uint64(1)<<50 + 99, data: []byte("tail")},
	}
	for _, tc := range cases {
		frameBuf = encodeDataFrame(frameBuf, tc.offset, tc.data)
		if &frameBuf[0] != basePtr {
			test.Fatalf("expected frameBuf backing array reuse for offset=%d len=%d", tc.offset, len(tc.data))
		}
		if len(frameBuf) != wsFrameHeaderSize+len(tc.data) {
			test.Fatalf("unexpected frame len: got %d, want %d", len(frameBuf), wsFrameHeaderSize+len(tc.data))
		}
		if frameBuf[0] != 1 {
			test.Fatalf("unexpected frame type: got %d, want 1", frameBuf[0])
		}
		if gotOffset := binary.BigEndian.Uint64(frameBuf[1:9]); gotOffset != tc.offset {
			test.Fatalf("unexpected offset: got %d, want %d", gotOffset, tc.offset)
		}
		if !bytes.Equal(frameBuf[9:], tc.data) {
			test.Fatalf("payload mismatch for offset=%d", tc.offset)
		}
	}

	// Verify zero heap allocations on hot path when buffer already fits.
	sample := bytes.Repeat([]byte("z"), terminals.FrameLimit)
	allocs := testing.AllocsPerRun(100, func() {
		frameBuf = encodeDataFrame(frameBuf, 123456, sample)
	})
	if allocs != 0 {
		test.Fatalf("expected 0 allocs per encoded frame, got %v", allocs)
	}

	// Verify oversized payload safely grows the buffer and subsequent frames reuse it.
	oversized := bytes.Repeat([]byte("o"), terminals.FrameLimit+16)
	frameBuf = encodeDataFrame(frameBuf, 999, oversized)
	if len(frameBuf) != wsFrameHeaderSize+len(oversized) || !bytes.Equal(frameBuf[9:], oversized) {
		test.Fatalf("oversized frame encode mismatch: len=%d", len(frameBuf))
	}
	grownPtr := &frameBuf[0]
	frameBuf = encodeDataFrame(frameBuf, 1000, []byte("ok"))
	if &frameBuf[0] != grownPtr {
		test.Fatal("expected grown frameBuf to be reused on subsequent frames")
	}
}

func TestWebSocketControlFrameWriteTimeout(test *testing.T) {
	if wsControlWriteTimeout != 10*time.Second {
		test.Fatalf("unexpected wsControlWriteTimeout: %v", wsControlWriteTimeout)
	}

	payloads := []struct {
		name    string
		payload []byte
	}{
		{name: "hello", payload: []byte(`{"type":"hello","version":1,"offset":"0"}`)},
		{name: "state", payload: []byte(`{"type":"state","status":"exited","exitCode":0}`)},
	}

	for _, tc := range payloads {
		test.Run(tc.name+"TimesOut", func(test *testing.T) {
			const timeout = 50 * time.Millisecond
			var gotType websocket.MessageType
			var gotPayload []byte
			var hadDeadline bool

			writer := stubWSWriter{
				writeFn: func(ctx context.Context, messageType websocket.MessageType, data []byte) error {
					gotType = messageType
					gotPayload = append([]byte(nil), data...)
					_, hadDeadline = ctx.Deadline()
					<-ctx.Done()
					return ctx.Err()
				},
			}

			start := time.Now()
			err := writeWSControlFrame(context.Background(), writer, timeout, tc.payload)
			elapsed := time.Since(start)

			if !errors.Is(err, context.DeadlineExceeded) {
				test.Fatalf("expected context.DeadlineExceeded, got %v", err)
			}
			if !hadDeadline {
				test.Fatal("expected control frame write context to carry a deadline")
			}
			if gotType != websocket.MessageText {
				test.Fatalf("expected MessageText, got %v", gotType)
			}
			if !bytes.Equal(gotPayload, tc.payload) {
				test.Fatalf("payload mismatch: got %q, want %q", gotPayload, tc.payload)
			}
			if elapsed > time.Second {
				test.Fatalf("control frame write blocked too long: %v", elapsed)
			}
		})

		test.Run(tc.name+"Succeeds", func(test *testing.T) {
			var gotType websocket.MessageType
			var gotPayload []byte
			var hadDeadline bool

			writer := stubWSWriter{
				writeFn: func(ctx context.Context, messageType websocket.MessageType, data []byte) error {
					gotType = messageType
					gotPayload = append([]byte(nil), data...)
					_, hadDeadline = ctx.Deadline()
					return nil
				},
			}

			if err := writeWSControlFrame(context.Background(), writer, 50*time.Millisecond, tc.payload); err != nil {
				test.Fatalf("expected nil error, got %v", err)
			}
			if !hadDeadline || gotType != websocket.MessageText || !bytes.Equal(gotPayload, tc.payload) {
				test.Fatalf("unexpected write call: deadline=%v type=%v payload=%q", hadDeadline, gotType, gotPayload)
			}
		})
	}

	test.Run("ParentCancellationPropagates", func(test *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		writer := stubWSWriter{
			writeFn: func(writeCtx context.Context, _ websocket.MessageType, _ []byte) error {
				<-writeCtx.Done()
				return writeCtx.Err()
			},
		}
		if err := writeWSControlFrame(ctx, writer, wsControlWriteTimeout, []byte(`{"type":"hello"}`)); !errors.Is(err, context.Canceled) {
			test.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func matchesOriginPattern(patterns []string, host string) bool {
	for _, pattern := range patterns {
		if matched, err := path.Match(strings.ToLower(pattern), strings.ToLower(host)); err == nil && matched {
			return true
		}
	}
	return false
}

func TestDirectOpenWebSocketOriginPatterns(test *testing.T) {
	origin, err := url.Parse("http://127.0.0.1:8622")
	if err != nil {
		test.Fatal(err)
	}
	server := &Server{
		config:  Config{Origin: origin.String(), DevOrigin: "http://127.0.0.1:5173", RequireAuth: false, Remote: false},
		origin:  origin,
		origins: map[string]bool{origin.String(): true, "http://127.0.0.1:5173": true},
	}
	patterns := server.originPatterns()
	for _, pattern := range patterns {
		if pattern == "*" {
			test.Fatal("direct-open WebSocket origin patterns must not include wildcard")
		}
	}
	for _, host := range []string{"127.0.0.1:8622", "127.0.0.1:5173", "127.0.0.1", "localhost:3000", "localhost", "[::1]:8622", "[::1]"} {
		if !matchesOriginPattern(patterns, host) {
			test.Fatalf("loopback origin host %q not allowed by %v", host, patterns)
		}
	}
	for _, host := range []string{"evil.example", "evil.example:8622", "127.0.0.1.evil.example", "localhost.evil.example", "0.0.0.0:8622"} {
		if matchesOriginPattern(patterns, host) {
			test.Fatalf("non-loopback origin host %q allowed by %v", host, patterns)
		}
	}

	configuredOrigin, err := url.Parse("http://workbench.internal:8622")
	if err != nil {
		test.Fatal(err)
	}
	configured := &Server{
		config:  Config{Origin: configuredOrigin.String(), RequireAuth: false, Remote: false},
		origin:  configuredOrigin,
		origins: map[string]bool{configuredOrigin.String(): true},
	}
	configuredPatterns := configured.originPatterns()
	if !matchesOriginPattern(configuredPatterns, "workbench.internal:8622") {
		test.Fatalf("configured origin host not allowed by %v", configuredPatterns)
	}
	if matchesOriginPattern(configuredPatterns, "evil.example") {
		test.Fatalf("unexpected origin host allowed by %v", configuredPatterns)
	}

	remoteOrigin, err := url.Parse("https://[::1]:8622")
	if err != nil {
		test.Fatal(err)
	}
	remote := &Server{
		config:  Config{Origin: remoteOrigin.String(), RequireAuth: true, Remote: true},
		origin:  remoteOrigin,
		origins: map[string]bool{remoteOrigin.String(): true},
	}
	remotePatterns := remote.originPatterns()
	if matchesOriginPattern(remotePatterns, "evil.example") || !matchesOriginPattern(remotePatterns, "[::1]:8622") {
		test.Fatalf("remote origin patterns mismatch: %v", remotePatterns)
	}
}
