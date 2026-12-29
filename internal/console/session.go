package console

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const consoleSessionCookie = "tally_console_session_v1"

type browserSessions struct {
	secret [32]byte
	ttl    time.Duration
}

type browserSessionPayload struct {
	Version   int    `json:"v"`
	Authority string `json:"authority"`
	IssuedAt  int64  `json:"issued_at"`
	ExpiresAt int64  `json:"expires_at"`
}

func newBrowserSessions() *browserSessions {
	sessions := &browserSessions{ttl: 24 * time.Hour}
	if _, err := rand.Read(sessions.secret[:]); err != nil {
		panic(err)
	}
	return sessions
}

func (s *browserSessions) issue(w http.ResponseWriter, r *http.Request) {
	if !trustedConsoleRequest(r) || s.valid(r) {
		return
	}
	authority, _, _ := consoleAuthority(r)
	now := time.Now()
	expires := now.Add(s.ttl)
	payload, _ := json.Marshal(browserSessionPayload{
		Version: 1, Authority: authority, IssuedAt: now.Unix(), ExpiresAt: expires.Unix(),
	})
	body := base64.RawURLEncoding.EncodeToString(payload)
	http.SetCookie(w, &http.Cookie{
		Name: consoleSessionCookie, Value: body + "." + s.sign(body), Path: "/",
		Expires: expires, MaxAge: int(s.ttl / time.Second), HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func (s *browserSessions) valid(r *http.Request) bool {
	authority, _, ok := consoleAuthority(r)
	if !ok {
		return false
	}
	cookie, err := r.Cookie(consoleSessionCookie)
	if err != nil {
		return false
	}
	body, signature, found := strings.Cut(cookie.Value, ".")
	if !found || body == "" || signature == "" || !hmac.Equal([]byte(signature), []byte(s.sign(body))) {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	var payload browserSessionPayload
	if json.Unmarshal(decoded, &payload) != nil || payload.Version != 1 || payload.Authority != authority {
		return false
	}
	now := time.Now().Unix()
	lifetime := payload.ExpiresAt - payload.IssuedAt
	return payload.IssuedAt <= now && payload.ExpiresAt > now && lifetime > 0 && lifetime <= int64(s.ttl/time.Second)
}

func (s *browserSessions) sign(body string) string {
	mac := hmac.New(sha256.New, s.secret[:])
	_, _ = mac.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func trustedConsoleRequest(r *http.Request) bool {
	authority, _, ok := consoleAuthority(r)
	if !ok {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none", "same-origin":
	default:
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.User == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		strings.EqualFold(parsed.Host, authority) && (parsed.Path == "" || parsed.Path == "/") &&
		parsed.RawQuery == "" && parsed.Fragment == ""
}

func consoleAuthority(r *http.Request) (string, string, bool) {
	if r.Host == "" || strings.ContainsAny(r.Host, " \t\r\n/\\") {
		return "", "", false
	}
	parsed, err := url.Parse("http://" + r.Host)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", false
	}
	hostname := strings.ToLower(parsed.Hostname())
	ip := net.ParseIP(hostname)
	if hostname != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", "", false
	}
	return strings.ToLower(parsed.Host), hostname, true
}
