package protocol

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const (
	maxRPCLineBytes = 16 * 1024 * 1024 // 16 MiB (supports screenshot artifacts)
)

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *uint64         `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("rpc error (%d): %s", e.Code, e.Message)
}

type RPCHandler func(ctx context.Context, params json.RawMessage) (any, error)

// RPCConn provides bidirectional newline-delimited JSON-RPC 2.0 over any stream.
type RPCConn struct {
	rwc     io.ReadWriteCloser
	writeMu sync.Mutex

	nextID atomic.Uint64

	pendingMu sync.Mutex
	pending   map[uint64]chan rpcEnvelope

	handlersMu sync.RWMutex
	handlers   map[string]RPCHandler

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func NewRPCConn(rwc io.ReadWriteCloser) *RPCConn {
	ctx, cancel := context.WithCancel(context.Background())
	return &RPCConn{
		rwc:      rwc,
		pending:  make(map[uint64]chan rpcEnvelope),
		handlers: make(map[string]RPCHandler),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
}

func (c *RPCConn) Handle(method string, h RPCHandler) {
	c.handlersMu.Lock()
	c.handlers[method] = h
	c.handlersMu.Unlock()
}

// Serve reads frames until EOF or Close. Call in a goroutine after registering handlers.
func (c *RPCConn) Serve() error {
	defer c.closeInternal()

	scanner := bufio.NewScanner(c.rwc)
	scanner.Buffer(make([]byte, 64*1024), maxRPCLineBytes)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var env rpcEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}

		// Response to an outbound Call
		if env.Method == "" && env.ID != nil {
			c.pendingMu.Lock()
			ch, ok := c.pending[*env.ID]
			if ok {
				delete(c.pending, *env.ID)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- env
			}
			continue
		}

		// Incoming Request or Notification
		if env.Method != "" {
			go c.dispatch(env)
		}
	}

	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (c *RPCConn) dispatch(env rpcEnvelope) {
	c.handlersMu.RLock()
	h, ok := c.handlers[env.Method]
	c.handlersMu.RUnlock()

	if !ok {
		if env.ID != nil {
			_ = c.writeEnvelope(rpcEnvelope{
				JSONRPC: "2.0",
				ID:      env.ID,
				Error:   &RPCError{Code: -32601, Message: fmt.Sprintf("method not found: %s", env.Method)},
			})
		}
		return
	}

	res, err := h(c.ctx, env.Params)
	if env.ID == nil {
		// Notification: no response expected.
		return
	}

	resp := rpcEnvelope{
		JSONRPC: "2.0",
		ID:      env.ID,
	}
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			resp.Error = rpcErr
		} else {
			resp.Error = &RPCError{Code: -32000, Message: err.Error()}
		}
	} else {
		if res == nil {
			resp.Result = json.RawMessage("null")
		} else {
			raw, mErr := json.Marshal(res)
			if mErr != nil {
				resp.Error = &RPCError{Code: -32603, Message: mErr.Error()}
			} else {
				resp.Result = raw
			}
		}
	}
	_ = c.writeEnvelope(resp)
}

func (c *RPCConn) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}

	ch := make(chan rpcEnvelope, 1)
	c.pendingMu.Lock()
	select {
	case <-c.done:
		c.pendingMu.Unlock()
		return errors.New("rpc connection closed")
	default:
		c.pending[id] = ch
	}
	c.pendingMu.Unlock()

	err := c.writeEnvelope(rpcEnvelope{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return err
	}

	select {
	case env, ok := <-ch:
		if !ok {
			return errors.New("rpc connection closed while waiting for response")
		}
		if env.Error != nil {
			return env.Error
		}
		if out != nil && len(env.Result) > 0 && string(env.Result) != "null" {
			return json.Unmarshal(env.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ctx.Err()
	case <-c.done:
		return errors.New("rpc connection closed")
	}
}

func (c *RPCConn) Notify(method string, params any) error {
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	return c.writeEnvelope(rpcEnvelope{
		JSONRPC: "2.0",
		Method:  method,
		Params:  rawParams,
	})
}

func (c *RPCConn) writeEnvelope(env rpcEnvelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.rwc.Write(b)
	return err
}

func (c *RPCConn) Done() <-chan struct{} {
	return c.done
}

func (c *RPCConn) Close() error {
	c.closeInternal()
	return c.rwc.Close()
}

func (c *RPCConn) closeInternal() {
	c.once.Do(func() {
		c.cancel()
		close(c.done)
		c.pendingMu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
	})
}
