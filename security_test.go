package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseTrustedProxyCIDRsSupportsSingleIPsIPv6AndLists(t *testing.T) {
	nets, err := parseTrustedProxyCIDRs(" 127.0.0.1 , 10.0.0.0/8 , , ::1 , fd00::/8 ")
	if err != nil {
		t.Fatalf("parseTrustedProxyCIDRs error: %v", err)
	}
	if len(nets) != 4 {
		t.Fatalf("len(nets) = %d, want 4", len(nets))
	}

	prev := trustedProxyNets
	t.Cleanup(func() { trustedProxyNets = prev })
	trustedProxyNets = nets

	cases := []struct {
		remote string
		xri    string
		xff    string
		want   string
	}{
		{
			remote: "127.0.0.1:51234",
			xri:    "203.0.113.10",
			xff:    "198.51.100.5, 127.0.0.1",
			want:   "203.0.113.10", // X-Real-IP takes precedence over X-Forwarded-For
		},
		{
			remote: "10.2.3.4:443",
			xri:    "not-an-ip",
			xff:    "203.0.113.44, 10.2.3.4",
			want:   "203.0.113.44", // falls back to valid X-Forwarded-For when X-Real-IP is malformed
		},
		{
			remote: "10.2.3.4:443",
			xri:    "not-an-ip",
			xff:    "also-bad, 10.2.3.4",
			want:   "10.2.3.4", // falls back to peer IP when both forwarded headers are invalid
		},
		{
			remote: "[::1]:60000",
			xff:    "2001:db8::42, ::1",
			want:   "2001:db8::42", // IPv6 trusted proxy + IPv6 forwarded client
		},
		{
			remote: "[fd12:3456::1]:443",
			xri:    "198.51.100.77",
			want:   "198.51.100.77", // IPv6 CIDR match
		},
		{
			remote: "198.51.100.20:9000",
			xri:    "203.0.113.99",
			xff:    "203.0.113.88",
			want:   "198.51.100.20", // untrusted peer cannot spoof headers even when TRUSTED_PROXY_CIDRS is set
		},
		{
			remote: "198.51.100.25",
			xri:    "203.0.113.99",
			want:   "198.51.100.25", // bare IP without port
		},
		{
			remote: "",
			want:   "unknown",
		},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		req.RemoteAddr = tc.remote
		if tc.xri != "" {
			req.Header.Set("X-Real-IP", tc.xri)
		}
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := requestClientKey(req); got != tc.want {
			t.Errorf("requestClientKey(remote=%q xri=%q xff=%q) = %q, want %q", tc.remote, tc.xri, tc.xff, got, tc.want)
		}
	}

	if _, err := parseTrustedProxyCIDRs("10.0.0.0/8,bad-entry"); err == nil {
		t.Fatal("expected mixed valid+invalid CIDR list to return an error")
	}
}

func TestLoginRateLimitIsolatesForwardedClientsBehindTrustedProxy(t *testing.T) {
	prev := trustedProxyNets
	t.Cleanup(func() { trustedProxyNets = prev })
	nets, err := parseTrustedProxyCIDRs("10.0.0.0/8")
	if err != nil {
		t.Fatalf("parseTrustedProxyCIDRs: %v", err)
	}
	trustedProxyNets = nets

	app := newTestApp(t)
	if _, err := app.db.CreateUser("admin", "correct horse battery"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Exhaust login failures for client A through trusted proxy 10.0.0.5.
	for i := 0; i < maxLoginFailures; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.RemoteAddr = "10.0.0.5:443"
		req.Header.Set("X-Forwarded-For", "203.0.113.10, 10.0.0.5")
		app.handleLogin(rr, req)
		if i == maxLoginFailures-1 && rr.Code != http.StatusTooManyRequests {
			t.Fatalf("client A lockout status = %d, want 429", rr.Code)
		}
	}

	// Client B behind the same trusted proxy can still log in cleanly.
	rrB := httptest.NewRecorder()
	reqB := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"correct horse battery"}`))
	reqB.RemoteAddr = "10.0.0.5:443"
	reqB.Header.Set("X-Forwarded-For", "203.0.113.20, 10.0.0.5")
	app.handleLogin(rrB, reqB)
	if rrB.Code != http.StatusOK {
		t.Fatalf("client B behind same proxy status = %d body=%s, want 200", rrB.Code, rrB.Body.String())
	}

	// Untrusted peer rotating spoofed X-Forwarded-For headers is still rate-limited by peer IP.
	var lastSpoof *httptest.ResponseRecorder
	for i := 0; i < maxLoginFailures; i++ {
		lastSpoof = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.RemoteAddr = "198.51.100.99:5555"
		req.Header.Set("X-Forwarded-For", "203.0.113."+jsonNumber(100+i))
		app.handleLogin(lastSpoof, req)
	}
	if lastSpoof.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofing untrusted peer status = %d, want 429", lastSpoof.Code)
	}
}

func TestSecurityHeadersEnforceFullCSPAndHardeningDefaults(t *testing.T) {
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	for _, path := range []string{"/", "/missing"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))

		if got := rr.Header().Get("Content-Security-Policy"); got != panelCSP {
			t.Fatalf("path %s CSP = %q, want %q", path, got, panelCSP)
		}
		if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("path %s X-Content-Type-Options = %q, want nosniff", path, got)
		}
		if got := rr.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("path %s X-Frame-Options = %q, want DENY", path, got)
		}
		if got := rr.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("path %s Referrer-Policy = %q, want no-referrer", path, got)
		}
		wantPerms := "camera=(), microphone=(), geolocation=(), payment=(), usb=()"
		if got := rr.Header().Get("Permissions-Policy"); got != wantPerms {
			t.Fatalf("path %s Permissions-Policy = %q, want %q", path, got, wantPerms)
		}
	}

	requiredDirectives := []string{
		"default-src 'self'",
		"base-uri 'none'",
		"object-src 'none'",
		"frame-ancestors 'none'",
		"form-action 'self'",
		"script-src 'self'",
		"font-src 'self'",
		"connect-src 'self'",
	}
	for _, dir := range requiredDirectives {
		if !strings.Contains(panelCSP, dir) {
			t.Errorf("panelCSP missing required directive %q: %s", dir, panelCSP)
		}
	}
	// Ensure script-src never permits unsafe-inline or unsafe-eval.
	for _, part := range strings.Split(panelCSP, ";") {
		directive := strings.TrimSpace(part)
		if strings.HasPrefix(directive, "script-src ") {
			if strings.Contains(directive, "unsafe-inline") || strings.Contains(directive, "unsafe-eval") {
				t.Fatalf("script-src must not allow unsafe inline/eval: %s", directive)
			}
		}
	}
}

func TestAuthMiddlewareSameOriginAndCookieSecurityFlags(t *testing.T) {
	app := newTestApp(t)
	jwtSecret = []byte("test-secret-for-same-origin-csrf-ok")
	token, err := generateToken(1, "admin")
	if err != nil {
		t.Fatalf("generateToken: %v", err)
	}

	protected := app.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	// Cookie POST without Origin/Referer is blocked.
	reqNoOrigin := httptest.NewRequest(http.MethodPost, "http://panel.example:9090/api/sites", nil)
	reqNoOrigin.Host = "panel.example:9090"
	reqNoOrigin.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rrNoOrigin := httptest.NewRecorder()
	protected(rrNoOrigin, reqNoOrigin)
	if rrNoOrigin.Code != http.StatusForbidden {
		t.Fatalf("cookie POST without Origin status = %d, want 403", rrNoOrigin.Code)
	}

	// Cookie POST with mismatched or malformed Origin (path/userinfo) is blocked.
	for _, badOrigin := range []string{
		"https://evil.example",
		"http://panel.example:9090/extra-path",
		"http://user@panel.example:9090",
	} {
		req := httptest.NewRequest(http.MethodPost, "http://panel.example:9090/api/sites", nil)
		req.Host = "panel.example:9090"
		req.Header.Set("Origin", badOrigin)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		rr := httptest.NewRecorder()
		protected(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("cookie POST with Origin %q status = %d, want 403", badOrigin, rr.Code)
		}
	}

	// Cookie POST with matching Origin succeeds.
	reqSameOrigin := httptest.NewRequest(http.MethodPost, "http://panel.example:9090/api/sites", nil)
	reqSameOrigin.Host = "panel.example:9090"
	reqSameOrigin.Header.Set("Origin", "http://panel.example:9090")
	reqSameOrigin.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rrSameOrigin := httptest.NewRecorder()
	protected(rrSameOrigin, reqSameOrigin)
	if rrSameOrigin.Code != http.StatusNoContent {
		t.Fatalf("cookie POST with same Origin status = %d, want 204", rrSameOrigin.Code)
	}

	// Cookie DELETE with matching Referer succeeds.
	reqSameReferer := httptest.NewRequest(http.MethodDelete, "http://panel.example:9090/api/sites/1", nil)
	reqSameReferer.Host = "panel.example:9090"
	reqSameReferer.Header.Set("Referer", "http://panel.example:9090/sites")
	reqSameReferer.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rrSameReferer := httptest.NewRecorder()
	protected(rrSameReferer, reqSameReferer)
	if rrSameReferer.Code != http.StatusNoContent {
		t.Fatalf("cookie DELETE with same Referer status = %d, want 204", rrSameReferer.Code)
	}

	// Bearer POST does not require browser Origin header.
	reqBearer := httptest.NewRequest(http.MethodPost, "http://panel.example:9090/api/sites", nil)
	reqBearer.Host = "panel.example:9090"
	reqBearer.Header.Set("Authorization", "Bearer "+token)
	rrBearer := httptest.NewRecorder()
	protected(rrBearer, reqBearer)
	if rrBearer.Code != http.StatusNoContent {
		t.Fatalf("bearer POST status = %d, want 204", rrBearer.Code)
	}

	// HTTPS requests set Secure=true on session cookies; plain HTTP sets Secure=false.
	tlsReq := httptest.NewRequest(http.MethodPost, "https://panel.example/api/auth/login", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	tlsRR := httptest.NewRecorder()
	app.setSessionCookie(tlsRR, tlsReq, token)
	tlsCookies := tlsRR.Result().Cookies()
	if len(tlsCookies) != 1 || !tlsCookies[0].Secure || !tlsCookies[0].HttpOnly || tlsCookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("TLS session cookie = %#v, want Secure+HttpOnly+SameSiteStrict", tlsCookies)
	}

	httpReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9090/api/auth/login", nil)
	httpRR := httptest.NewRecorder()
	app.setSessionCookie(httpRR, httpReq, token)
	httpCookies := httpRR.Result().Cookies()
	if len(httpCookies) != 1 || httpCookies[0].Secure || !httpCookies[0].HttpOnly || httpCookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("HTTP session cookie = %#v, want Secure=false+HttpOnly+SameSiteStrict", httpCookies)
	}

	// Same-origin OPTIONS preflight returns 204 without executing next handler.
	nextCalled := false
	corsHandler := panelCORS(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	})
	optReq := httptest.NewRequest(http.MethodOptions, "http://panel.example/api/sites", nil)
	optReq.Host = "panel.example"
	optReq.Header.Set("Origin", "http://panel.example")
	optRR := httptest.NewRecorder()
	corsHandler(optRR, optReq)
	if optRR.Code != http.StatusNoContent || nextCalled {
		t.Fatalf("OPTIONS status=%d nextCalled=%v, want 204 false", optRR.Code, nextCalled)
	}
	if got := optRR.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("Allow-Credentials = %q, want true", got)
	}
}
