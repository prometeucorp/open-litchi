package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	defaultPingInterval   = 20 * time.Second
	defaultPingTimeout    = 10 * time.Second
	defaultHalfCloseGrace = 250 * time.Millisecond
)

// SSHProxyOptions configures `litchi env ssh-proxy`.
type SSHProxyOptions struct {
	EnvID      string
	Port       int
	AutoResume bool
	Overrides  ConfigOverrides
}

// RunSSHProxy connects stdin/stdout to /ws/v1/environments/{id}/tcp?port=<port>.
// ZERO diagnostics are ever written to rt.Stdout; all logs/errors go to rt.Stderr.
func RunSSHProxy(ctx context.Context, rt Runtime, client *Client, opts SSHProxyOptions) error {
	envID := strings.TrimSpace(opts.EnvID)
	if envID == "" {
		return errUsage{msg: "--env is required"}
	}
	port := opts.Port
	if port == 0 {
		port = DefaultSSHPort
	}
	if port < 1 || port > 65535 {
		return errUsage{msg: fmt.Sprintf("invalid --port %d (must be 1..65535)", port)}
	}

	ws, err := client.DialEnvTCP(ctx, envID, port)
	if err != nil {
		if IsHibernated(err) && opts.AutoResume {
			fmt.Fprintf(rt.Stderr, "litchi: environment %s is hibernated; resuming...\n", envID)
			resumeReq := ResumeEnvironmentRequest{WaitReady: true}

			// Best-effort: re-attach existing local managed pubkey if present on disk,
			// since hibernation clears VM tmpfs /run/litchi/authorized_keys.
			if pubKeys := findManagedPublicKeys(ctx, rt, client, envID, opts.Overrides.ConfigPath); len(pubKeys) > 0 {
				resumeReq.SSHPublicKeys = pubKeys
			}

			res, resumeErr := client.ResumeEnvironment(ctx, envID, resumeReq)
			if resumeErr != nil {
				return fmt.Errorf("auto-resume environment %s: %w", envID, resumeErr)
			}
			env := res.Environment
			if res.StatusCode == 202 || env.State == "creating" || env.State == "resuming" {
				readyEnv, waitErr := client.WaitEnvironmentReady(ctx, envID, rt.Stderr)
				if waitErr != nil {
					return fmt.Errorf("wait for environment %s resume: %w", envID, waitErr)
				}
				if readyEnv != nil && readyEnv.ID != "" {
					env = *readyEnv
				}
			}

			// Best-effort: pin refreshed tmpfs host key in known_hosts before TCP dial.
			if env.SSHHostPublicKey != "" {
				if homeDir, hErr := rt.HomeDir(); hErr == nil && homeDir != "" {
					sshHost := ResolveSSHHost(env, nil)
					if pinErr := PinKnownHost(DefaultKnownHostsPath(homeDir), sshHost, env.SSHHostPublicKey); pinErr != nil {
						fmt.Fprintf(rt.Stderr, "litchi: warning: failed to update known_hosts for %s: %v\n", sshHost, pinErr)
					}
				}
			}

			ws, err = client.DialEnvTCP(ctx, envID, port)
		}
		if err != nil {
			if IsHibernated(err) {
				return fmt.Errorf("environment %s is hibernated (pass --auto-resume or run `litchi env resume --env %s`)", envID, envID)
			}
			return fmt.Errorf("connect tcp tunnel for environment %s: %w", envID, err)
		}
	}

	spliceCtx, cancelSplice := context.WithCancel(ctx)
	defer cancelSplice()

	wsConn := websocket.NetConn(spliceCtx, ws, websocket.MessageBinary)
	ws.SetReadLimit(wsReadLimitBytes)

	pingInterval := rt.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	halfCloseGrace := rt.HalfCloseGrace
	if halfCloseGrace <= 0 {
		halfCloseGrace = defaultHalfCloseGrace
	}

	// Keepalive ping loop prevents intermediate proxies/NAT from dropping idle SSH tunnels.
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-spliceCtx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(spliceCtx, defaultPingTimeout)
				err := ws.Ping(pingCtx)
				pingCancel()
				if err != nil {
					if spliceCtx.Err() == nil {
						fmt.Fprintf(rt.Stderr, "litchi: ssh-proxy keepalive ping failed: %v\n", err)
						cancelSplice()
					}
					return
				}
			}
		}
	}()

	wsDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(rt.Stdout, wsConn)
		wsDone <- err
	}()

	stdinDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(wsConn, rt.Stdin)
		stdinDone <- err
	}()

	var finalErr error
	select {
	case err := <-wsDone:
		// Remote closed first; close tunnel and exit cleanly without blocking on stdin.
		cancelSplice()
		_ = ws.Close(websocket.StatusNormalClosure, "")
		<-pingDone
		if err != nil && !isBenignProxyCloseError(err) {
			finalErr = err
		}
	case stdinErr := <-stdinDone:
		// Local stdin reached EOF. Allow brief drain for any in-flight remote bytes,
		// then perform a clean WebSocket close handshake and wait for wsDone so
		// stdout writes complete before returning.
		drainTimer := time.NewTimer(halfCloseGrace)
		select {
		case wsErr := <-wsDone:
			drainTimer.Stop()
			cancelSplice()
			_ = ws.Close(websocket.StatusNormalClosure, "")
			<-pingDone
			if wsErr != nil && !isBenignProxyCloseError(wsErr) {
				finalErr = wsErr
			}
		case <-drainTimer.C:
			_ = ws.Close(websocket.StatusNormalClosure, "")
			wsErr := <-wsDone
			cancelSplice()
			<-pingDone
			if wsErr != nil && !isBenignProxyCloseError(wsErr) && stdinErr == nil {
				finalErr = wsErr
			}
		case <-ctx.Done():
			drainTimer.Stop()
			cancelSplice()
			_ = ws.Close(websocket.StatusGoingAway, "interrupted")
			<-wsDone
			<-pingDone
			finalErr = ctx.Err()
		}
		if finalErr == nil && stdinErr != nil && !isBenignProxyCloseError(stdinErr) {
			finalErr = stdinErr
		}
	case <-ctx.Done():
		cancelSplice()
		_ = ws.Close(websocket.StatusGoingAway, "interrupted")
		<-wsDone
		<-pingDone
		finalErr = ctx.Err()
	}

	return finalErr
}

func isBenignProxyCloseError(err error) bool {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
		return true
	}
	status := websocket.CloseStatus(err)
	if status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway || status == websocket.StatusNoStatusRcvd {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "statusnormalclosure") ||
		strings.Contains(msg, "statusgoingaway") ||
		strings.Contains(msg, "use of closed network connection")
}

// InteractiveSSHOptions configures `litchi ssh <id>`.
type InteractiveSSHOptions struct {
	EnvID      string
	Port       int
	User       string
	AutoResume bool
	ExtraArgs  []string
	Overrides  ConfigOverrides
}

// RunInteractiveSSH prepares managed SSH key + known_hosts pin and execs OpenSSH
// with ProxyCommand pointing to this litchi binary.
func RunInteractiveSSH(ctx context.Context, rt Runtime, client *Client, opts InteractiveSSHOptions) error {
	envID := strings.TrimSpace(opts.EnvID)
	if envID == "" {
		return errUsage{msg: "usage: litchi ssh <env-id-or-slug> [--port 22] [--user litchi] [--auto-resume] [-- <ssh-args...>]"}
	}

	detail, err := client.GetEnvironment(ctx, envID)
	if err != nil {
		return fmt.Errorf("fetch environment %s: %w", envID, err)
	}
	env := detail.Environment
	if env.ID == "" {
		env.ID = envID
	}

	conn, _ := client.GetConnection(ctx, env.ID)

	homeDir, err := rt.HomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	keysDir, err := ResolveKeysDir(rt, opts.Overrides.ConfigPath)
	if err != nil {
		return err
	}

	keyBase := SanitizeKeyBase(env.Slug, env.ID)
	kp, created, err := EnsureManagedKeypair(keysDir, keyBase)
	if err != nil {
		return fmt.Errorf("prepare SSH keypair: %w", err)
	}

	if env.State == "hibernated" && opts.AutoResume {
		fmt.Fprintf(rt.Stderr, "litchi: environment %s is hibernated; resuming...\n", env.ID)
		res, resumeErr := client.ResumeEnvironment(ctx, env.ID, ResumeEnvironmentRequest{
			SSHPublicKeys: []string{kp.PublicKeyAuthorized},
			WaitReady:     true,
		})
		if resumeErr != nil {
			return fmt.Errorf("auto-resume environment %s: %w", env.ID, resumeErr)
		}
		if res.StatusCode == 202 || res.Environment.State == "creating" || res.Environment.State == "resuming" {
			readyEnv, waitErr := client.WaitEnvironmentReady(ctx, env.ID, rt.Stderr)
			if waitErr != nil {
				return fmt.Errorf("wait for resume: %w", waitErr)
			}
			env = *readyEnv
		} else if res.Environment.ID != "" {
			env = res.Environment
		}
		conn, _ = client.GetConnection(ctx, env.ID)
		created = false
	}

	if created {
		if err := client.AddSSHKeys(ctx, env.ID, []string{kp.PublicKeyAuthorized}); err != nil {
			return fmt.Errorf("register managed SSH key on environment %s: %w", env.ID, err)
		}
	}

	sshHost := ResolveSSHHost(env, conn)
	sshUser := firstNonEmpty(opts.User, ResolveSSHUser(env, conn))
	sshPort := opts.Port
	if sshPort <= 0 {
		sshPort = ResolveSSHPort(env, conn)
	}
	knownHostsPath := DefaultKnownHostsPath(homeDir)

	hostPubKey := ResolveSSHHostPublicKey(env, conn)
	if hostPubKey != "" {
		if err := PinKnownHost(knownHostsPath, sshHost, hostPubKey); err != nil {
			return fmt.Errorf("pin SSH host key in known_hosts: %w", err)
		}
	} else {
		fmt.Fprintf(rt.Stderr, "litchi: warning: server did not return ssh_host_public_key for %s\n", sshHost)
	}

	exePath, err := rt.ExecutablePath()
	if err != nil {
		exePath = "litchi"
	}
	proxyCmd := BuildSSHProxyCommand(exePath, env.ID, sshPort, opts.AutoResume, opts.Overrides)

	sshArgs := []string{
		"-i", kp.PrivateKeyPath,
		"-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + knownHostsPath,
		"-o", "ProxyCommand=" + proxyCmd,
		"-p", strconv.Itoa(sshPort),
		fmt.Sprintf("%s@%s", sshUser, sshHost),
	}
	sshArgs = append(sshArgs, opts.ExtraArgs...)

	if rt.ExecSSH != nil {
		return rt.ExecSSH(ctx, "ssh", sshArgs)
	}

	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	cmd.Stdin = rt.Stdin
	cmd.Stdout = rt.Stdout
	cmd.Stderr = rt.Stderr
	return cmd.Run()
}

func findManagedPublicKeys(ctx context.Context, rt Runtime, client *Client, envID, configPathOverride string) []string {
	keysDir, err := ResolveKeysDir(rt, configPathOverride)
	if err != nil || keysDir == "" {
		return nil
	}

	candidates := []string{SanitizeKeyBase("", envID)}
	if detail, err := client.GetEnvironment(ctx, envID); err == nil && detail != nil {
		if detail.Environment.Slug != "" {
			candidates = append([]string{SanitizeKeyBase(detail.Environment.Slug, "")}, candidates...)
		}
	}

	seen := make(map[string]bool)
	var keys []string
	for _, base := range candidates {
		if base == "" || seen[base] {
			continue
		}
		seen[base] = true
		pubPath := filepath.Join(keysDir, base+"_ed25519.pub")
		if raw, err := os.ReadFile(pubPath); err == nil {
			if norm, normErr := normalizeAuthorizedPublicKey(string(raw)); normErr == nil && norm != "" {
				keys = append(keys, norm)
				return keys
			}
		}
	}
	return nil
}
