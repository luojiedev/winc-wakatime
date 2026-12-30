package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"
)

// chunkedReader delivers at most maxChunk bytes per Read call to test split/fragmented frames.
type chunkedReader struct {
	data     []byte
	offset   int
	maxChunk int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.maxChunk {
		n = r.maxChunk
	}
	rem := len(r.data) - r.offset
	if n > rem {
		n = rem
	}
	copy(p[:n], r.data[r.offset:r.offset+n])
	r.offset += n
	return n, nil
}

func TestReadFrameStickyAndFragmented(t *testing.T) {
	msg1 := `{"jsonrpc":"2.0","method":"winc/initialize","params":{"protocol":1}}`
	msg2 := `{"jsonrpc":"2.0","method":"winc/documentSaved","params":{"document":7,"path":"/tmp/你好 空格.go"}}`

	var stream bytes.Buffer
	fmt.Fprintf(&stream, "Content-Length: %d\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n%s", len(msg1), msg1)
	fmt.Fprintf(&stream, "Content-Length: %d\r\n\r\n%s", len(msg2), msg2)

	// Read 3 bytes at a time across two concatenated ("sticky") frames.
	r := bufio.NewReader(&chunkedReader{data: stream.Bytes(), maxChunk: 3})

	got1, err := ReadFrame(r)
	if err != nil {
		t.Fatalf("ReadFrame 1 failed: %v", err)
	}
	if string(got1) != msg1 {
		t.Fatalf("frame 1 mismatch:\ngot:  %s\nwant: %s", got1, msg1)
	}

	got2, err := ReadFrame(r)
	if err != nil {
		t.Fatalf("ReadFrame 2 failed: %v", err)
	}
	if string(got2) != msg2 {
		t.Fatalf("frame 2 mismatch:\ngot:  %s\nwant: %s", got2, msg2)
	}

	if _, err := ReadFrame(r); err != io.EOF {
		t.Fatalf("expected io.EOF after last frame, got %v", err)
	}
}

func TestConnConcurrentWritesAndCallResponse(t *testing.T) {
	clientInR, hostOutW := io.Pipe()
	hostInR, clientOutW := io.Pipe()

	conn := NewConn(clientInR, clientOutW)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var receivedMethods []string
	var methodsMu sync.Mutex

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- conn.Serve(ctx, func(method string, params json.RawMessage) {
			methodsMu.Lock()
			receivedMethods = append(receivedMethods, method)
			methodsMu.Unlock()
		})
	}()

	// Mock host: reads requests/notifications from clientOutW and responds to winc/getSecret.
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		r := bufio.NewReader(hostInR)
		for {
			body, err := ReadFrame(r)
			if err != nil {
				return
			}
			var msg Message
			if err := json.Unmarshal(body, &msg); err != nil {
				t.Errorf("host failed to parse frame: %v", err)
				return
			}
			if msg.Method == "winc/getSecret" && msg.ID != nil {
				resp := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"value":"waka_secret_123"}}`, string(*msg.ID))
				_ = WriteFrame(hostOutW, []byte(resp))
			}
		}
	}()

	// Fire concurrent notifications alongside a Call to verify mutex safety.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := conn.Notify("winc/setStatus", map[string]any{"id": "wakatime", "text": fmt.Sprintf("t%d", idx)}); err != nil {
				t.Errorf("Notify failed: %v", err)
			}
		}(i)
	}

	callCtx, callCancel := context.WithTimeout(ctx, 2*time.Second)
	defer callCancel()
	var secretRes struct {
		Value *string `json:"value"`
	}
	if err := conn.Call(callCtx, "winc/getSecret", map[string]string{"key": "apiKey"}, &secretRes); err != nil {
		t.Fatalf("Call winc/getSecret failed: %v", err)
	}
	if secretRes.Value == nil || *secretRes.Value != "waka_secret_123" {
		t.Fatalf("unexpected secret result: %+v", secretRes)
	}

	// Send notification from host to client.
	_ = WriteFrame(hostOutW, []byte(`{"jsonrpc":"2.0","method":"winc/exit"}`))

	wg.Wait()
	_ = hostOutW.Close()
	_ = clientOutW.Close()

	if err := <-serveDone; err != nil {
		t.Fatalf("Serve returned unexpected error: %v", err)
	}
	<-hostDone

	methodsMu.Lock()
	defer methodsMu.Unlock()
	if len(receivedMethods) != 1 || receivedMethods[0] != "winc/exit" {
		t.Fatalf("expected [winc/exit], got %v", receivedMethods)
	}
}
