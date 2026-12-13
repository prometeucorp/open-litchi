package vmagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

const DefaultLLMProxyAddr = "127.0.0.1:9102"

// llmProxyRelay listens on a VM-local loopback address (default 127.0.0.1:9102)
// and tunnels raw HTTP traffic over VM-initiated yamux StreamLLMProxy streams
// through litchi-node -> litchi-server with zero host network exposure.
type llmProxyRelay struct {
	daemon *Daemon
	ln     net.Listener
	addr   string

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func startLLMProxyRelay(ctx context.Context, d *Daemon, listenAddr string) (*llmProxyRelay, error) {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = DefaultLLMProxyAddr
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		// If default port 9102 is already taken (e.g. multiple local mock instances),
		// fall back to an ephemeral loopback port so sessions remain isolated.
		if listenAddr == DefaultLLMProxyAddr {
			ln, err = net.Listen("tcp", "127.0.0.1:0")
		}
		if err != nil {
			return nil, fmt.Errorf("listen llm proxy relay %q: %w", listenAddr, err)
		}
	}

	relay := &llmProxyRelay{
		daemon: d,
		ln:     ln,
		addr:   ln.Addr().String(),
	}

	relay.wg.Add(1)
	go func() {
		defer relay.wg.Done()
		relay.acceptLoop(ctx)
	}()

	return relay, nil
}

func (r *llmProxyRelay) Addr() string {
	return r.addr
}

func (r *llmProxyRelay) AnthropicBaseURL() string {
	return "http://" + r.addr + "/llm-proxy/anthropic"
}

func (r *llmProxyRelay) OpenAIBaseURL() string {
	return "http://" + r.addr + "/llm-proxy/openai"
}

func (r *llmProxyRelay) GeminiBaseURL() string {
	return "http://" + r.addr + "/llm-proxy/gemini"
}

func (r *llmProxyRelay) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()

	err := r.ln.Close()
	r.wg.Wait()
	return err
}

func (r *llmProxyRelay) acceptLoop(ctx context.Context) {
	for {
		conn, err := r.ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			r.mu.Lock()
			closed := r.closed
			r.mu.Unlock()
			if closed {
				return
			}
			continue
		}

		r.wg.Add(1)
		go func(c net.Conn) {
			defer r.wg.Done()
			r.handleConn(ctx, c)
		}(conn)
	}
}

func (r *llmProxyRelay) handleConn(ctx context.Context, localConn net.Conn) {
	defer localConn.Close()

	stream, err := r.daemon.openUpstreamStream(ctx, protocol.StreamHeader{
		Kind:      protocol.StreamLLMProxy,
		SessionID: r.daemon.getSessionID(),
	})
	if err != nil {
		// Return a clean 502 HTTP response so callers get a diagnostic error instead of abrupt RST.
		_, _ = io.WriteString(localConn, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n{\"error\":\"llm proxy tunnel unavailable\"}\n")
		return
	}
	defer stream.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, localConn)
		_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(localConn, stream)
		if tc, ok := localConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		_ = localConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	}()

	wg.Wait()
}
