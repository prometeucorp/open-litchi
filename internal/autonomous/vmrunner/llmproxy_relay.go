package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

const DefaultLLMProxyAddr = "127.0.0.1:9102"

// llmProxyRelay listens on a VM-local loopback address (default 127.0.0.1:9102)
// and tunnels raw HTTP traffic over VM-initiated yamux StreamLLMProxy streams
// through litchi-node -> litchi-server with zero host network exposure.
type llmProxyRelay struct {
	daemon *vmagent.Daemon
	ln     net.Listener
	addr   string

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func startLLMProxyRelay(ctx context.Context, d *vmagent.Daemon, listenAddr string) (*llmProxyRelay, error) {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = DefaultLLMProxyAddr
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		// If default port 9102 is already taken (e.g. multiple local mock instances),
		// fall back to an ephemeral loopback port so environments remain isolated.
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

	stream, err := r.daemon.OpenUpstreamStream(ctx, protocol.StreamHeader{
		Kind:  aprotocol.StreamLLMProxy,
		EnvID: r.daemon.EnvID(),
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

// effectiveLLMProxyProviders resolves the active providers for cfg. When Enabled
// is true and no individual provider flags are set, all three providers are
// enabled for backward compatibility.
func effectiveLLMProxyProviders(cfg *aprotocol.LLMProxyRuntimeConfig) aprotocol.LLMProxyProviders {
	if cfg == nil || !cfg.Enabled {
		return aprotocol.LLMProxyProviders{}
	}
	if !cfg.Providers.Any() {
		return aprotocol.LLMProxyProviders{
			Anthropic: true,
			OpenAI:    true,
			Gemini:    true,
		}
	}
	return cfg.Providers
}

// buildLLMProxyEnvDelta computes the per-provider runtime env variables to set
// and previously proxy-owned keys to unset so e.g. Claude subscription OAuth
// can coexist cleanly with a proxied OpenAI API key without clobbering.
func buildLLMProxyEnvDelta(
	cfg *aprotocol.LLMProxyRuntimeConfig,
	relay *llmProxyRelay,
	prevOwned map[string]struct{},
) (set map[string]string, unset []string, owned map[string]struct{}) {
	set = make(map[string]string)
	owned = make(map[string]struct{})

	if cfg != nil && cfg.Enabled && relay != nil {
		p := effectiveLLMProxyProviders(cfg)
		if p.Anthropic {
			set["ANTHROPIC_BASE_URL"] = relay.AnthropicBaseURL()
			owned["ANTHROPIC_BASE_URL"] = struct{}{}
			if cfg.Token != "" {
				set["ANTHROPIC_API_KEY"] = cfg.Token
				owned["ANTHROPIC_API_KEY"] = struct{}{}
			}
		}
		if p.OpenAI {
			set["OPENAI_BASE_URL"] = relay.OpenAIBaseURL()
			owned["OPENAI_BASE_URL"] = struct{}{}
			if cfg.Token != "" {
				set["OPENAI_API_KEY"] = cfg.Token
				owned["OPENAI_API_KEY"] = struct{}{}
			}
		}
		if p.Gemini {
			set["GOOGLE_GEMINI_BASE_URL"] = relay.GeminiBaseURL()
			owned["GOOGLE_GEMINI_BASE_URL"] = struct{}{}
			if cfg.Token != "" {
				set["GEMINI_API_KEY"] = cfg.Token
				owned["GEMINI_API_KEY"] = struct{}{}
			}
		}
	}

	for k := range prevOwned {
		if _, stillOwned := owned[k]; !stillOwned {
			unset = append(unset, k)
		}
	}
	sort.Strings(unset)
	if len(set) == 0 {
		set = nil
	}
	if len(owned) == 0 {
		owned = nil
	}
	return set, unset, owned
}
