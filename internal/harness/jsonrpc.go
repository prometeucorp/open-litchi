package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

type jsonrpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *jsonrpcError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("jsonrpc error %d", e.Code)
}

type jsonrpcIncoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcReply struct {
	result json.RawMessage
	err    error
}

// jsonrpcConn manages bidirectional newline-delimited JSON-RPC 2.0 over stdio.
type jsonrpcConn struct {
	stdin   io.WriteCloser
	writeMu sync.Mutex

	nextID atomic.Int64

	mu      sync.Mutex
	pending map[string]chan jsonrpcReply
	closed  bool
	exitErr error

	onNotification func(method string, params json.RawMessage)
	onRequest      func(id json.RawMessage, method string, params json.RawMessage)
	onNonJSON      func(line string)
}

func newJSONRPCConn(
	stdin io.WriteCloser,
	onNotification func(method string, params json.RawMessage),
	onRequest func(id json.RawMessage, method string, params json.RawMessage),
	onNonJSON func(line string),
) *jsonrpcConn {
	return &jsonrpcConn{
		stdin:          stdin,
		pending:        make(map[string]chan jsonrpcReply),
		onNotification: onNotification,
		onRequest:      onRequest,
		onNonJSON:      onNonJSON,
	}
}

func normalizeRPCIDKey(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return "s:" + s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return "n:" + n.String()
	}
	return string(raw)
}

func (c *jsonrpcConn) ReadLoop(stdout io.Reader) {
	readLinesBounded(stdout, maxStreamLineBytes, func(line string) {
		var msg jsonrpcIncoming
		if err := json.Unmarshal([]byte(line), &msg); err != nil || (msg.Method == "" && len(msg.ID) == 0) {
			if c.onNonJSON != nil {
				c.onNonJSON(line)
			}
			return
		}

		// Server -> Client request (has both method and id).
		if msg.Method != "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			if c.onRequest != nil {
				idCopy := append(json.RawMessage(nil), msg.ID...)
				paramsCopy := append(json.RawMessage(nil), msg.Params...)
				method := msg.Method
				go c.onRequest(idCopy, method, paramsCopy)
			}
			return
		}

		// Server -> Client notification (has method, no id).
		if msg.Method != "" {
			if c.onNotification != nil {
				c.onNotification(msg.Method, msg.Params)
			}
			return
		}

		// Response to a Client -> Server request.
		key := normalizeRPCIDKey(msg.ID)
		c.mu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.mu.Unlock()
		if ok {
			if msg.Error != nil {
				ch <- jsonrpcReply{err: msg.Error}
			} else {
				ch <- jsonrpcReply{result: msg.Result}
			}
		}
	})
}

func (c *jsonrpcConn) FailAll(err error) {
	if err == nil {
		err = errors.New("jsonrpc connection closed")
	}
	c.mu.Lock()
	c.closed = true
	c.exitErr = err
	pending := c.pending
	c.pending = make(map[string]chan jsonrpcReply)
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- jsonrpcReply{err: err}
	}
}

func (c *jsonrpcConn) CloseStdin() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
}

func (c *jsonrpcConn) writeJSON(payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdin == nil {
		return errors.New("jsonrpc stdin is closed")
	}
	_, err = c.stdin.Write(b)
	return err
}

func (c *jsonrpcConn) Call(ctx context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	rawID, _ := json.Marshal(id)
	key := normalizeRPCIDKey(rawID)
	replyCh := make(chan jsonrpcReply, 1)

	c.mu.Lock()
	if c.closed {
		exitErr := c.exitErr
		c.mu.Unlock()
		if exitErr != nil {
			return exitErr
		}
		return errors.New("jsonrpc connection closed")
	}
	c.pending[key] = replyCh
	c.mu.Unlock()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		req["params"] = params
	}
	if err := c.writeJSON(req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return err
	}

	select {
	case rep := <-replyCh:
		if rep.err != nil {
			return rep.err
		}
		if out != nil && len(rep.result) > 0 {
			if err := json.Unmarshal(rep.result, out); err != nil {
				return fmt.Errorf("decode %s response: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *jsonrpcConn) Notify(method string, params any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	return c.writeJSON(msg)
}

func (c *jsonrpcConn) Respond(id json.RawMessage, result any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	}
	return c.writeJSON(msg)
}

func (c *jsonrpcConn) RespondError(id json.RawMessage, code int, message string) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	return c.writeJSON(msg)
}
