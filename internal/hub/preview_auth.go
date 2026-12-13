package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

const (
	previewTicketTTL         = 60 * time.Second
	previewSessionCookieTTL  = 12 * time.Hour
	previewCookieNameHTTPS   = "__Host-litchi_preview"
	previewCookieNameHTTP    = "litchi_preview_session"
	operatorTokenCookieName  = "litchi_token"
	maxPreviewNextPathLength = 2048
)

var strippedLitchiCookieNames = map[string]struct{}{
	previewCookieNameHTTPS:  {},
	previewCookieNameHTTP:   {},
	operatorTokenCookieName: {},
}

type previewAuthTicket struct {
	envID     string
	port      int
	expiresAt time.Time
}

type previewAuthManager struct {
	scheme  string
	hmacKey []byte

	mu      sync.Mutex
	tickets map[string]previewAuthTicket
}

func newPreviewAuthManager(authToken, scheme string) *previewAuthManager {
	var key []byte
	if strings.TrimSpace(authToken) != "" {
		sum := sha256.Sum256([]byte("litchi-preview-auth-v2:" + authToken))
		key = sum[:]
	} else {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	if scheme != "https" {
		scheme = "http"
	}
	return &previewAuthManager{
		scheme:  scheme,
		hmacKey: key,
		tickets: make(map[string]previewAuthTicket),
	}
}

func (m *previewAuthManager) cookieName() string {
	if m.scheme == "https" {
		return previewCookieNameHTTPS
	}
	return previewCookieNameHTTP
}

func (m *previewAuthManager) mintTicket(envID string, port int, now time.Time) (string, time.Time, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	raw, err := randomHex(24)
	if err != nil {
		return "", time.Time{}, err
	}
	exp := now.Add(previewTicketTTL)

	m.mu.Lock()
	// Opportunistically prune expired tickets to keep map bounded.
	for tok, tk := range m.tickets {
		if !now.Before(tk.expiresAt) {
			delete(m.tickets, tok)
		}
	}
	m.tickets[raw] = previewAuthTicket{
		envID:     envID,
		port:      port,
		expiresAt: exp,
	}
	m.mu.Unlock()
	return raw, exp, nil
}

// consumeTicket atomically validates and burns a single-use ticket bound to (envID, port).
func (m *previewAuthManager) consumeTicket(token, envID string, port int, now time.Time) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	tk, ok := m.tickets[token]
	if !ok {
		return false
	}
	if !now.Before(tk.expiresAt) {
		delete(m.tickets, token)
		return false
	}
	if tk.envID != envID || tk.port != port {
		return false
	}
	delete(m.tickets, token)
	return true
}

func (m *previewAuthManager) buildSessionCookie(envID string, port int, now time.Time) *http.Cookie {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	exp := now.Add(previewSessionCookieTTL)
	payload := fmt.Sprintf("%s|%d|%d", envID, port, exp.Unix())
	payloadB64 := base64.RawURLEncoding.EncodeToString([]byte(payload))
	sig := m.sign(payloadB64)
	value := payloadB64 + "." + sig

	// SECURITY: Host-only cookie (Domain intentionally omitted so sibling preview
	// subdomains cannot read or forge cookies across environments or ports).
	return &http.Cookie{
		Name:     m.cookieName(),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   m.scheme == "https",
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(previewSessionCookieTTL.Seconds()),
	}
}

func (m *previewAuthManager) verifySessionCookie(r *http.Request, envID string, port int, now time.Time) bool {
	if r == nil {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	c, err := r.Cookie(m.cookieName())
	if err != nil || c == nil || c.Value == "" {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 2 {
		return false
	}
	payloadB64, sigHex := parts[0], parts[1]
	expectedSig := m.sign(payloadB64)
	if !ConstantTimeEqual(sigHex, expectedSig) {
		return false
	}

	rawPayload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return false
	}
	fields := strings.Split(string(rawPayload), "|")
	if len(fields) != 3 {
		return false
	}
	cookieEnvID := fields[0]
	cookiePort, err := strconv.Atoi(fields[1])
	if err != nil {
		return false
	}
	expUnix, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return false
	}
	if cookieEnvID != envID || cookiePort != port {
		return false
	}
	return now.Unix() < expUnix
}

func (m *previewAuthManager) sign(payload string) string {
	mac := hmac.New(sha256.New, m.hmacKey)
	_, _ = mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func normalizePreviewDomain(raw string) string {
	d := strings.TrimSpace(raw)
	d = strings.TrimPrefix(d, "https://")
	d = strings.TrimPrefix(d, "http://")
	d = strings.TrimPrefix(d, "*.")
	d = strings.TrimPrefix(d, ".")
	d = strings.TrimRight(d, "/")
	return strings.ToLower(d)
}

func normalizePreviewScheme(rawScheme, publicURL string) string {
	s := strings.ToLower(strings.TrimSpace(rawScheme))
	if s == "https" || s == "http" {
		return s
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(publicURL)), "https://") {
		return "https"
	}
	return "http"
}

func stripHostPort(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

// parseWildcardPreviewHost parses `<slug>-<port>.<previewDomain>` from an HTTP Host header.
// Because slugs may contain hyphens, the port is split from the rightmost hyphen.
func parseWildcardPreviewHost(reqHost, previewDomain string) (slug string, port int, ok bool) {
	baseDomain := stripHostPort(previewDomain)
	if baseDomain == "" {
		return "", 0, false
	}
	host := stripHostPort(reqHost)
	suffix := "." + baseDomain
	if !strings.HasSuffix(host, suffix) {
		return "", 0, false
	}
	label := strings.TrimSuffix(host, suffix)
	if label == "" || strings.Contains(label, ".") {
		return "", 0, false
	}
	dash := strings.LastIndexByte(label, '-')
	if dash <= 0 || dash >= len(label)-1 {
		return "", 0, false
	}
	slug = label[:dash]
	portStr := label[dash+1:]
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, false
	}
	if err := store.ValidateEnvSlug(slug); err != nil {
		return "", 0, false
	}
	return slug, p, true
}

// validatePreviewNextPath strictly validates an in-origin redirect path to block
// open redirects, protocol-relative URLs, backslashes, and header/CRLF injection.
func validatePreviewNextPath(raw string) (string, error) {
	if raw == "" {
		return "/", nil
	}
	if len(raw) > maxPreviewNextPathLength {
		return "", errors.New("next path too long")
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "", errors.New("next path contains invalid characters")
		}
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") {
		return "", errors.New("next must be a safe relative path starting with '/'")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid next path: %w", err)
	}
	if u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return "", errors.New("next must not contain scheme or host")
	}
	return raw, nil
}

// stripLitchiAuthCookies removes Open Litchi auth cookies using RFC 6265 parsing
// before forwarding requests upstream to untrusted sandboxed dev servers.
func stripLitchiAuthCookies(req *http.Request) {
	if req == nil || req.Header.Get("Cookie") == "" {
		return
	}
	cookies := req.Cookies()
	if len(cookies) == 0 {
		req.Header.Del("Cookie")
		return
	}
	kept := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if _, strip := strippedLitchiCookieNames[c.Name]; strip {
			continue
		}
		kept = append(kept, c.Name+"="+c.Value)
	}
	if len(kept) == 0 {
		req.Header.Del("Cookie")
		return
	}
	req.Header.Set("Cookie", strings.Join(kept, "; "))
}

func isBrowserNavigation(r *http.Request) bool {
	if r == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")), "navigate") {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func (h *Hub) wildcardOrigin(slug string, port int) string {
	return fmt.Sprintf("%s://%s-%d.%s", h.previewScheme, slug, port, h.previewDomain)
}

func (h *Hub) controlPlaneBaseURL(r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(h.cfg.PublicURL), "/"); pub != "" {
		return pub
	}
	return requestBaseURL(r)
}

// controlPlaneBaseURLForWildcard returns the main Hub origin for redirecting
// unauthenticated wildcard preview browsers to /api/v1/previews/authorize.
// When PublicURL is unset, it strips the `<slug>-<port>.` subdomain label from
// r.Host so the redirect targets the apex Hub host rather than looping on the
// wildcard preview host.
func (h *Hub) controlPlaneBaseURLForWildcard(r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(h.cfg.PublicURL), "/"); pub != "" {
		return pub
	}
	if r != nil && strings.TrimSpace(r.Host) != "" {
		scheme := h.previewScheme
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		if idx := strings.IndexByte(r.Host, '.'); idx >= 0 && idx+1 < len(r.Host) {
			return scheme + "://" + strings.TrimSpace(r.Host[idx+1:])
		}
	}
	return h.previewScheme + "://" + h.previewDomain
}

// handlePreviewAuthorize validates operator authentication on the main Hub origin
// and redirects to `<slug>-<port>.<preview_domain>/_litchi_auth?ticket=<t>&next=<path>`
// with a 60-second single-use ticket.
func (h *Hub) handlePreviewAuthorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	envKey := strings.TrimSpace(r.URL.Query().Get("env"))
	portStr := strings.TrimSpace(r.URL.Query().Get("port"))
	nextRaw := r.URL.Query().Get("next")

	nextPath, err := validatePreviewNextPath(nextRaw)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		WriteJSONError(w, http.StatusBadRequest, "invalid preview port")
		return
	}
	if protocol.IsBlockedPreviewPort(port) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("preview port %d is blocked", port))
		return
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), envKey)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	envExists := err == nil && env != nil && env.State != protocol.EnvStateDestroyed

	// SECURITY: Enforce operator authentication before revealing whether a private
	// or nonexistent environment slug/ID exists (prevents unauthenticated slug oracle).
	if h.cfg.AuthToken != "" && !(envExists && env.PublicPreviews) && !h.IsOperatorAuthorized(r) {
		if isBrowserNavigation(r) {
			returnTo := "/?return_to=" + url.QueryEscape(r.URL.RequestURI())
			http.Redirect(w, r, returnTo, http.StatusFound)
			return
		}
		WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	if !envExists {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}

	if h.previewDomain == "" || env.Slug == "" {
		target := fmt.Sprintf("/preview/%s/%d%s", env.ID, port, nextPath)
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	if h.cfg.AuthToken == "" || env.PublicPreviews {
		http.Redirect(w, r, h.wildcardOrigin(env.Slug, port)+nextPath, http.StatusFound)
		return
	}

	ticket, _, err := h.previewAuth.mintTicket(env.ID, port, time.Now().UTC())
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "failed to mint preview auth ticket")
		return
	}
	q := url.Values{}
	q.Set("ticket", ticket)
	q.Set("next", nextPath)
	target := h.wildcardOrigin(env.Slug, port) + "/_litchi_auth?" + q.Encode()
	http.Redirect(w, r, target, http.StatusFound)
}

func (h *Hub) handleWildcardAuthCallback(w http.ResponseWriter, r *http.Request, env *store.Environment, port int) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	nextPath, err := validatePreviewNextPath(r.URL.Query().Get("next"))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if h.cfg.AuthToken == "" || env.PublicPreviews {
		http.Redirect(w, r, nextPath, http.StatusFound)
		return
	}

	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if !h.previewAuth.consumeTicket(ticket, env.ID, port, time.Now().UTC()) {
		WriteJSONError(w, http.StatusUnauthorized, "invalid or expired preview auth ticket")
		return
	}

	cookie := h.previewAuth.buildSessionCookie(env.ID, port, time.Now().UTC())
	http.SetCookie(w, cookie)
	http.Redirect(w, r, nextPath, http.StatusFound)
}
