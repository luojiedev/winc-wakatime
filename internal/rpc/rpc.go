package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// MaxFrameBytes bounds incoming frames to avoid runaway allocations (64 MiB).
	MaxFrameBytes = 64 * 1024 * 1024

	// ErrCodeMethodNotFound is standard JSON-RPC 2.0 Method not found.
	ErrCodeMethodNotFound = -32601
)

// ResponseError represents a JSON-RPC 2.0 error object.
type ResponseError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

// Message represents an incoming JSON-RPC 2.0 envelope (notification, request, or response).
type Message struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *ResponseError   `json:"error,omitempty"`
}

// ReadFrame reads a single Content-Length framed payload from r.
// It cleanly handles fragmented reads and back-to-back concatenated frames.
func ReadFrame(r *bufio.Reader) ([]byte, error) {
	contentLength := -1
	sawHeader := false

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && !sawHeader && len(line) == 0 {
				return nil, io.EOF
			}
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}

		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if !sawHeader {
				// Ignore stray blank lines before a header block.
				continue
			}
			break
		}

		sawHeader = true
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("invalid header line: %q", trimmed)
		}
		name := strings.TrimSpace(trimmed[:colon])
		value := strings.TrimSpace(trimmed[colon+1:])
		if strings.EqualFold(name, "Content-Length") {
			n, convErr := strconv.Atoi(value)
			if convErr != nil || n < 0 {
				return nil, fmt.Errorf("invalid Content-Length: %q", value)
			}
			if n > MaxFrameBytes {
				return nil, fmt.Errorf("Content-Length %d exceeds limit %d", n, MaxFrameBytes)
			}
			contentLength = n
		}
	}

	if contentLength < 0 {
		return nil, errors.New("missing Content-Length header")
	}

	body := make([]byte, contentLength)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// WriteFrame writes a single Content-Length framed payload to w.
func WriteFrame(w io.Writer, payload []byte) error {
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(payload))
	if _, err := io.WriteString(w, header); err != nil {
		return err
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	if flusher, ok := w.(interface{ Flush() error }); ok {
		return flusher.Flush()
	}
	return nil
}

type callResponse struct {
	result json.RawMessage
	err    error
}

// Conn manages Content-Length framed JSON-RPC 2.0 I/O over stdin/stdout.
type Conn struct {
	reader *bufio.Reader
	writer io.Writer

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan callResponse
	closed    bool
}

// NewConn creates a new JSON-RPC 2.0 connection over r and w.
func NewConn(r io.Reader, w io.Writer) *Conn {
	return &Conn{
		reader:  bufio.NewReaderSize(r, 64*1024),
		writer:  w,
		pending: make(map[string]chan callResponse),
	}
}

// Notify sends a JSON-RPC 2.0 notification (no id) to the host.
func (c *Conn) Notify(method string, params any) error {
	env := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return c.writeJSON(env)
}

// Call sends a JSON-RPC 2.0 request to the host and waits for its response.
func (c *Conn) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	idKey := strconv.FormatInt(id, 10)
	ch := make(chan callResponse, 1)

	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return io.EOF
	}
	c.pending[idKey] = ch
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
	}()

	env := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := c.writeJSON(env); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case resp := <-ch:
		if resp.err != nil {
			return resp.err
		}
		if out != nil && len(resp.result) > 0 && string(resp.result) != "null" {
			return json.Unmarshal(resp.result, out)
		}
		return nil
	}
}

// ReplyError sends a JSON-RPC 2.0 error response for an incoming host request.
func (c *Conn) ReplyError(id json.RawMessage, code int, message string) error {
	env := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *ResponseError  `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Error: &ResponseError{
			Code:    code,
			Message: message,
		},
	}
	return c.writeJSON(env)
}

func (c *Conn) writeJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return WriteFrame(c.writer, payload)
}

// NotificationHandler processes an incoming JSON-RPC notification from Winc.
type NotificationHandler func(method string, params json.RawMessage)

// Serve reads frames until EOF or error, dispatching responses to pending Call waiters
// and incoming notifications to handler.
func (c *Conn) Serve(ctx context.Context, handler NotificationHandler) error {
	defer c.closePending(io.EOF)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		body, err := ReadFrame(c.reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		var msg Message
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		// Response to one of our outgoing requests (has id, no method).
		if msg.Method == "" && msg.ID != nil {
			c.dispatchResponse(*msg.ID, msg.Result, msg.Error)
			continue
		}

		// Incoming request from host (has both id and method).
		if msg.Method != "" && msg.ID != nil {
			_ = c.ReplyError(*msg.ID, ErrCodeMethodNotFound, "method not supported: "+msg.Method)
			continue
		}

		// Incoming notification from host.
		if msg.Method != "" && handler != nil {
			handler(msg.Method, msg.Params)
		}
	}
}

func (c *Conn) dispatchResponse(rawID json.RawMessage, result json.RawMessage, rpcErr *ResponseError) {
	key := normalizeIDKey(rawID)
	c.pendingMu.Lock()
	ch, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
	}
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	var err error
	if rpcErr != nil {
		err = rpcErr
	}
	ch <- callResponse{result: result, err: err}
}

func (c *Conn) closePending(err error) {
	c.pendingMu.Lock()
	c.closed = true
	for k, ch := range c.pending {
		ch <- callResponse{err: err}
		delete(c.pending, k)
	}
	c.pendingMu.Unlock()
}

func normalizeIDKey(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return strconv.FormatInt(n, 10)
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str
	}
	return s
}
