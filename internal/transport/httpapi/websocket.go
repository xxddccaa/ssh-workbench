package httpapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"sshworkbench/internal/fault"
	"sshworkbench/internal/terminals"
)

const (
	wsPingInterval        = 15 * time.Second
	wsPongTimeout         = 10 * time.Second
	wsControlWriteTimeout = 10 * time.Second
	wsFrameHeaderSize     = 9
)

type wsWriter interface {
	Write(ctx context.Context, messageType websocket.MessageType, data []byte) error
}

func writeWSControlFrame(ctx context.Context, writer wsWriter, timeout time.Duration, payload []byte) error {
	writeContext, cancelWrite := context.WithTimeout(ctx, timeout)
	defer cancelWrite()
	return writer.Write(writeContext, websocket.MessageText, payload)
}

func encodeDataFrame(buf []byte, offset uint64, data []byte) []byte {
	needed := wsFrameHeaderSize + len(data)
	if cap(buf) < needed {
		buf = make([]byte, needed)
	} else {
		buf = buf[:needed]
	}
	buf[0] = 1
	binary.BigEndian.PutUint64(buf[1:9], offset)
	copy(buf[9:], data)
	return buf
}

func (server *Server) terminalSocket(response http.ResponseWriter, request *http.Request) {
	session, err := server.Terminals.Get(owner(request), request.PathValue("terminalID"))
	if err != nil {
		writeError(response, err)
		return
	}
	resume := request.URL.Query().Get("resume") == "1"
	var offset uint64
	var snapshot *terminals.Snapshot
	if resume {
		captured, attachErr := session.AttachWithSnapshot()
		if attachErr != nil {
			writeError(response, attachErr)
			return
		}
		offset = captured.Offset
		snapshot = &captured
	} else {
		parsedOffset, parseErr := strconv.ParseUint(request.URL.Query().Get("offset"), 10, 64)
		if parseErr != nil {
			writeError(response, fault.New(400, "invalid_offset", "终端偏移无效。"))
			return
		}
		if attachErr := session.Attach(parsedOffset); attachErr != nil {
			writeError(response, attachErr)
			return
		}
		offset = parsedOffset
	}
	defer session.Detach()
	connection, err := websocket.Accept(response, request, &websocket.AcceptOptions{OriginPatterns: server.originPatterns(), CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer connection.CloseNow()
	connection.SetReadLimit(terminals.FrameLimit + 9)
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	var acknowledged atomic.Uint64
	var sent atomic.Uint64
	var lastActivity atomic.Int64
	acknowledged.Store(offset)
	sent.Store(offset)
	lastActivity.Store(time.Now().UnixNano())
	credit := make(chan struct{}, 1)
	go func() {
		defer cancel()
		defer connection.Close(websocket.StatusPolicyViolation, "terminal input ended")
		for {
			messageType, data, err := connection.Read(ctx)
			if err != nil {
				return
			}
			lastActivity.Store(time.Now().UnixNano())
			if messageType == websocket.MessageBinary {
				if len(data) < 2 || data[0] != 2 || len(data)-1 > terminals.FrameLimit {
					return
				}
				if err := session.Write(data[1:]); err != nil {
					return
				}
				continue
			}
			var control struct {
				Type   string `json:"type"`
				Offset string `json:"offset,omitempty"`
				Rows   int    `json:"rows,omitempty"`
				Cols   int    `json:"cols,omitempty"`
			}
			if err := json.Unmarshal(data, &control); err != nil {
				return
			}
			switch control.Type {
			case "ack":
				confirmed, err := strconv.ParseUint(control.Offset, 10, 64)
				if err != nil || confirmed < acknowledged.Load() || confirmed > sent.Load() {
					return
				}
				if err := session.Stream().Ack(confirmed); err != nil {
					return
				}
				acknowledged.Store(confirmed)
				select {
				case credit <- struct{}{}:
				default:
				}
			case "resize":
				if err := terminals.ValidateSize(control.Rows, control.Cols); err != nil {
					return
				}
				if err := session.Resize(control.Rows, control.Cols); err != nil && session.Info().Status == "closed" {
					return
				}
			default:
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Skip ping probes while the client is actively sending ACKs or
				// input during heavy output bursts so brief rendering load does
				// not spuriously tear down a healthy WebSocket.
				if time.Since(time.Unix(0, lastActivity.Load())) < wsPingInterval {
					continue
				}
				pingContext, cancelPing := context.WithTimeout(ctx, wsPongTimeout)
				err := connection.Ping(pingContext)
				cancelPing()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	helloPayload := map[string]any{"type": "hello", "version": 1, "offset": strconv.FormatUint(offset, 10)}
	if snapshot != nil {
		helloPayload["rows"] = snapshot.Rows
		helloPayload["cols"] = snapshot.Cols
		helloPayload["snapshot"] = true
	}
	hello, _ := json.Marshal(helloPayload)
	if err := writeWSControlFrame(ctx, connection, wsControlWriteTimeout, hello); err != nil {
		return
	}
	if snapshot != nil {
		frame := make([]byte, 9+len(snapshot.Data))
		frame[0] = 3
		binary.BigEndian.PutUint64(frame[1:9], snapshot.Offset)
		copy(frame[9:], snapshot.Data)
		writeContext, cancelWrite := context.WithTimeout(ctx, 15*time.Second)
		err = connection.Write(writeContext, websocket.MessageBinary, frame)
		cancelWrite()
		if err != nil {
			return
		}
	}
	frameBuf := make([]byte, 0, wsFrameHeaderSize+terminals.FrameLimit)
	for {
		outstanding := offset - acknowledged.Load()
		if outstanding >= terminals.WindowLimit {
			select {
			case <-ctx.Done():
				return
			case <-credit:
				continue
			}
		}
		chunk, err := session.Stream().Next(ctx, offset)
		if err != nil {
			if err == io.EOF {
				info := session.Info()
				message := map[string]any{"type": "state", "status": info.Status}
				if info.ExitCode != nil {
					message["exitCode"] = *info.ExitCode
				}
				if info.ExitSignal != "" {
					message["exitSignal"] = info.ExitSignal
				}
				state, _ := json.Marshal(message)
				if err := writeWSControlFrame(ctx, connection, wsControlWriteTimeout, state); err != nil {
					return
				}
				connection.Close(websocket.StatusNormalClosure, "terminal ended")
			}
			return
		}
		available := terminals.WindowLimit - outstanding
		data := chunk.Data[:min(uint64(len(chunk.Data)), available)]
		frameBuf = encodeDataFrame(frameBuf, chunk.Offset, data)
		sent.Store(offset + uint64(len(data)))
		writeContext, cancelWrite := context.WithTimeout(ctx, 10*time.Second)
		err = connection.Write(writeContext, websocket.MessageBinary, frameBuf)
		cancelWrite()
		if err != nil {
			return
		}
		offset += uint64(len(data))
	}
}

var originPatternEscaper = strings.NewReplacer(
	`\`, `\\`,
	`*`, `\*`,
	`?`, `\?`,
	`[`, `\[`,
	`]`, `\]`,
)

func originPattern(host string) string {
	return originPatternEscaper.Replace(host)
}

func originHost(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Host
}

func (server *Server) originPatterns() []string {
	if !server.config.RequireAuth && !server.config.Remote {
		// Direct-open mode is loopback-only. boundary() validates the request
		// Host and Origin; these patterns keep the WebSocket handshake itself
		// restricted to loopback and explicitly configured origins as well.
		patterns := make([]string, 0, 8)
		for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
			escaped := originPattern(host)
			patterns = append(patterns, escaped, escaped+":*")
		}
		if server.origin != nil && server.origin.Host != "" {
			patterns = append(patterns, originPattern(server.origin.Host))
		}
		if host := originHost(server.config.DevOrigin); host != "" {
			patterns = append(patterns, originPattern(host))
		}
		return patterns
	}
	patterns := make([]string, 0, 2)
	if server.origin != nil && server.origin.Host != "" {
		patterns = append(patterns, originPattern(server.origin.Host))
	}
	if host := originHost(server.config.DevOrigin); host != "" {
		patterns = append(patterns, originPattern(host))
	}
	return patterns
}
