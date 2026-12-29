package console

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsoleSessionStartsWithoutLoginOrBrowserToken(t *testing.T) {
	mux := newTestMux(&fakeStore{}, &fakeGateway{})
	cookie := issueTestConsoleSession(t, mux, "http://127.0.0.1:8081/", nil)

	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8081/console/api/overview", nil)
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("cookie-authenticated overview status = %d, body = %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "maint-secret") || strings.Contains(response.Body.String(), "biz-secret") {
		t.Fatalf("overview leaked credentials: %s", response.Body.String())
	}
}

func TestConsoleSessionRejectsTamperingAndCrossSiteRequests(t *testing.T) {
	mux := newTestMux(&fakeStore{}, &fakeGateway{})
	cookie := issueTestConsoleSession(t, mux, "http://127.0.0.1:8081/", nil)

	tests := []struct {
		name       string
		url        string
		mutate     func(*http.Request, *http.Cookie)
		wantStatus int
	}{
		{
			name: "tampered signature", url: "http://127.0.0.1:8081/console/api/overview", wantStatus: http.StatusUnauthorized,
			mutate: func(_ *http.Request, cookie *http.Cookie) {
				replacement := "A"
				if strings.HasSuffix(cookie.Value, replacement) {
					replacement = "B"
				}
				cookie.Value = cookie.Value[:len(cookie.Value)-1] + replacement
			},
		},
		{
			name: "authority mismatch", url: "http://localhost:8081/console/api/overview", wantStatus: http.StatusUnauthorized,
			mutate: func(_ *http.Request, _ *http.Cookie) {},
		},
		{
			name: "DNS rebinding host", url: "http://127.0.0.1.evil.example:8081/console/api/overview", wantStatus: http.StatusUnauthorized,
			mutate: func(_ *http.Request, _ *http.Cookie) {},
		},
		{
			name: "cross-site fetch", url: "http://127.0.0.1:8081/console/api/overview", wantStatus: http.StatusForbidden,
			mutate: func(request *http.Request, _ *http.Cookie) { request.Header.Set("Sec-Fetch-Site", "cross-site") },
		},
		{
			name: "foreign origin", url: "http://127.0.0.1:8081/console/api/overview", wantStatus: http.StatusForbidden,
			mutate: func(request *http.Request, _ *http.Cookie) { request.Header.Set("Origin", "https://attacker.example") },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.url, nil)
			request.AddCookie(cookie)
			mutated := *cookie
			test.mutate(request, &mutated)
			request.Header.Set("Cookie", mutated.Name+"="+mutated.Value)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", response.Code, test.wantStatus, response.Body.String())
			}
		})
	}
}

func TestConsoleSessionBootstrapRequiresTrustedLoopbackNavigation(t *testing.T) {
	mux := newTestMux(&fakeStore{}, &fakeGateway{})
	for _, test := range []struct {
		name string
		url  string
		site string
	}{
		{name: "non-loopback host", url: "http://example.com/"},
		{name: "cross-site navigation", url: "http://127.0.0.1:8081/", site: "cross-site"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.url, nil)
			if test.site != "" {
				request.Header.Set("Sec-Fetch-Site", test.site)
			}
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != http.StatusOK || len(response.Result().Cookies()) != 0 {
				t.Fatalf("untrusted bootstrap status = %d, cookies = %v", response.Code, response.Result().Cookies())
			}
		})
	}
}

func issueTestConsoleSession(t *testing.T, handler http.Handler, target string, mutate func(*http.Request)) *http.Cookie {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, target, nil)
	if mutate != nil {
		mutate(request)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("index status = %d, body = %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if strings.Contains(body, "login-form") || strings.Contains(body, "login-token") || strings.Contains(body, "maint-secret") {
		t.Fatalf("index contains login UI or credentials: %s", body)
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name != consoleSessionCookie {
			continue
		}
		if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.MaxAge <= 0 {
			t.Fatalf("unsafe session cookie: %+v", cookie)
		}
		if strings.Contains(cookie.Value, "maint-secret") {
			t.Fatal("session cookie contains the maintenance token")
		}
		return cookie
	}
	t.Fatalf("index did not issue a console session: %v", response.Header())
	return nil
}
