package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestNormalizeTargetURL(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantScheme string
		wantHost   string
		wantErr    bool
	}{
		{
			name:       "bare host and port defaults to http",
			input:      "127.0.0.1:8096",
			wantScheme: "http",
			wantHost:   "127.0.0.1:8096",
		},
		{
			name:       "preserves https and trims whitespace",
			input:      "  https://emby.example.com:8920  ",
			wantScheme: "https",
			wantHost:   "emby.example.com:8920",
		},
		{
			name:       "preserves http with path",
			input:      "http://media.local/emby",
			wantScheme: "http",
			wantHost:   "media.local",
		},
		{
			name:    "rejects empty target",
			input:   "   ",
			wantErr: true,
		},
		{
			name:    "rejects scheme without host",
			input:   "https://",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeTargetURL(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizeTargetURL(%q) = %v, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeTargetURL(%q) error = %v", tc.input, err)
			}
			if got.Scheme != tc.wantScheme || got.Host != tc.wantHost {
				t.Fatalf("normalizeTargetURL(%q) = %s://%s, want %s://%s", tc.input, got.Scheme, got.Host, tc.wantScheme, tc.wantHost)
			}
		})
	}
}

func TestIsPlaybackRequestAndTargetSelection(t *testing.T) {
	apiTarget, _ := url.Parse("http://api.example.com:8096")
	playbackTarget, _ := url.Parse("https://cdn.example.com:8443")

	tests := []struct {
		path         string
		wantPlayback bool
	}{
		{"/videos/42/stream", true},
		{"/Emby/Videos/42/original.mkv", true},
		{"/audio/7/universal", true},
		{"/emby/audio/7/stream.mp3", true},
		{"/LiveTv/LiveStreamFiles/abc/stream.ts", true},
		{"/emby/livetv/channels", true},
		{"/Items/99/Download", true},
		{"/emby/items/99/file", true},
		{"/System/Info/Public", false},
		{"/Items/99/Images/Primary", false},
		{"/emby/Items/99", false},
		{"/Users/AuthenticateByName", false},
	}

	for _, tc := range tests {
		if got := isPlaybackRequest(tc.path); got != tc.wantPlayback {
			t.Errorf("isPlaybackRequest(%q) = %v, want %v", tc.path, got, tc.wantPlayback)
		}
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+tc.path, nil)
		gotTarget := upstreamTargetForRequest(req, apiTarget, playbackTarget)
		wantTarget := apiTarget
		if tc.wantPlayback {
			wantTarget = playbackTarget
		}
		if gotTarget != wantTarget {
			t.Errorf("upstreamTargetForRequest(%q) = %s, want %s", tc.path, gotTarget, wantTarget)
		}
		if fallback := upstreamTargetForRequest(req, apiTarget, nil); fallback != apiTarget {
			t.Errorf("upstreamTargetForRequest(%q, nil playback) = %s, want %s", tc.path, fallback, apiTarget)
		}
	}
}

func TestProxyRewritesHostAndUAHeadersPerUpstream(t *testing.T) {
	app := newTestApp(t)

	var (
		mu              sync.Mutex
		apiHost         string
		apiUA           string
		apiEmbyAuth     string
		playbackHost    string
		playbackUA      string
		playbackAuthHdr string
	)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apiHost = r.Host
		apiUA = r.Header.Get("User-Agent")
		apiEmbyAuth = r.Header.Get("X-Emby-Authorization")
		mu.Unlock()
		w.Write([]byte("api-ok"))
	}))
	defer apiServer.Close()

	playbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		playbackHost = r.Host
		playbackUA = r.Header.Get("User-Agent")
		playbackAuthHdr = r.Header.Get("Authorization")
		mu.Unlock()
		w.Write([]byte("playback-ok"))
	}))
	defer playbackServer.Close()

	apiURL, _ := url.Parse(apiServer.URL)
	playbackURL, _ := url.Parse(playbackServer.URL)

	// Playback target comes from stream_hosts when playback_target_url is omitted.
	streamHostsJSON := fmt.Sprintf(`[%q]`, playbackServer.URL)
	site, err := app.db.CreateSite("host-rewrite", freePort(t), apiServer.URL, "", "direct", streamHostsJSON, "web", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { app.pm.StopSite(site.ID) })

	req1, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/System/Info", site.ListenPort), nil)
	req1.Header.Set("User-Agent", "CustomClient/0.1")
	req1.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Custom", Device="Mac", Version="0.1"`)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("GET API route: %v", err)
	}
	body1 := mustReadBody(t, resp1)
	resp1.Body.Close()
	if body1 != "api-ok" {
		t.Fatalf("api body = %q, want api-ok", body1)
	}

	req2, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/Items/42/Download", site.ListenPort), nil)
	req2.Header.Set("User-Agent", "CustomClient/0.1")
	req2.Header.Set("Authorization", `MediaBrowser Client="Custom", Version="0.1"`)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET playback route: %v", err)
	}
	body2 := mustReadBody(t, resp2)
	resp2.Body.Close()
	if body2 != "playback-ok" {
		t.Fatalf("playback body = %q, want playback-ok", body2)
	}

	wantProfile := getUAProfile("web")
	mu.Lock()
	defer mu.Unlock()
	if apiHost != apiURL.Host {
		t.Fatalf("upstream API Host = %q, want %q", apiHost, apiURL.Host)
	}
	if apiUA != wantProfile.UserAgent {
		t.Fatalf("upstream API UA = %q, want %q", apiUA, wantProfile.UserAgent)
	}
	if !strings.Contains(apiEmbyAuth, `Client="Emby Web"`) || !strings.Contains(apiEmbyAuth, `Version="4.9.0.42"`) {
		t.Fatalf("rewritten X-Emby-Authorization = %q", apiEmbyAuth)
	}
	if playbackHost != playbackURL.Host {
		t.Fatalf("upstream playback Host = %q, want %q", playbackHost, playbackURL.Host)
	}
	if playbackUA != wantProfile.UserAgent {
		t.Fatalf("upstream playback UA = %q, want %q", playbackUA, wantProfile.UserAgent)
	}
	if !strings.Contains(playbackAuthHdr, `Client="Emby Web"`) || !strings.Contains(playbackAuthHdr, `Version="4.9.0.42"`) {
		t.Fatalf("rewritten Authorization = %q", playbackAuthHdr)
	}
}

func TestProxyRedirectModeFollowsAllowlistedPlaybackHostOnly(t *testing.T) {
	app := newTestApp(t)

	var (
		mu               sync.Mutex
		followedHost     string
		followedUA       string
		untrustedHit     bool
		redirectHopCount int
	)

	allowedCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		followedHost = r.Host
		followedUA = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Write([]byte("stream-bytes"))
	}))
	defer allowedCDN.Close()

	untrustedCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		untrustedHit = true
		mu.Unlock()
		w.Write([]byte("should-not-follow"))
	}))
	defer untrustedCDN.Close()

	var loopServer *httptest.Server
	loopServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		redirectHopCount++
		mu.Unlock()
		http.Redirect(w, r, loopServer.URL+"/next", http.StatusFound)
	}))
	defer loopServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/videos/1/stream":
			http.Redirect(w, r, allowedCDN.URL+"/chunk.ts", http.StatusFound)
		case "/videos/2/stream":
			http.Redirect(w, r, untrustedCDN.URL+"/evil.ts", http.StatusFound)
		case "/videos/3/stream":
			http.Redirect(w, r, loopServer.URL+"/start", http.StatusTemporaryRedirect)
		default:
			w.Write([]byte("api:" + r.URL.Path))
		}
	}))
	defer apiServer.Close()

	streamHostsJSON := fmt.Sprintf(`[%q]`, loopServer.URL)
	site, err := app.db.CreateSite("redirect-mode", freePort(t), apiServer.URL, allowedCDN.URL, "redirect", streamHostsJSON, "client", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { app.pm.StopSite(site.ID) })

	noFollowClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Allowlisted playback host redirect is followed server-side with Host and UA rewritten.
	resp1, err := noFollowClient.Get(fmt.Sprintf("http://127.0.0.1:%d/videos/1/stream", site.ListenPort))
	if err != nil {
		t.Fatalf("GET allowed redirect: %v", err)
	}
	body1 := mustReadBody(t, resp1)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || body1 != "stream-bytes" {
		t.Fatalf("allowed redirect status=%d body=%q, want 200 stream-bytes", resp1.StatusCode, body1)
	}
	allowedURL, _ := url.Parse(allowedCDN.URL)
	mu.Lock()
	if followedHost != allowedURL.Host {
		t.Fatalf("followed redirect Host = %q, want %q", followedHost, allowedURL.Host)
	}
	if followedUA != getUAProfile("client").UserAgent {
		t.Fatalf("followed redirect UA = %q, want %q", followedUA, getUAProfile("client").UserAgent)
	}
	mu.Unlock()

	// 2. Unlisted external redirect host is NOT followed server-side; 302 passes through.
	resp2, err := noFollowClient.Get(fmt.Sprintf("http://127.0.0.1:%d/videos/2/stream", site.ListenPort))
	if err != nil {
		t.Fatalf("GET untrusted redirect: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		t.Fatalf("untrusted redirect status = %d, want 302", resp2.StatusCode)
	}
	if loc := resp2.Header.Get("Location"); loc != untrustedCDN.URL+"/evil.ts" {
		t.Fatalf("untrusted redirect Location = %q", loc)
	}
	mu.Lock()
	if untrustedHit {
		t.Fatal("proxy must not follow redirects to unlisted external hosts")
	}
	mu.Unlock()

	// 3. Redirect loop on allowlisted host is bounded at 3 hops.
	resp3, err := noFollowClient.Get(fmt.Sprintf("http://127.0.0.1:%d/videos/3/stream", site.ListenPort))
	if err != nil {
		t.Fatalf("GET loop redirect: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusFound {
		t.Fatalf("bounded redirect loop status = %d, want 302", resp3.StatusCode)
	}
	mu.Lock()
	if redirectHopCount != 3 {
		t.Fatalf("redirect loop hops = %d, want 3", redirectHopCount)
	}
	mu.Unlock()
}

func TestProxyEnforcesTrafficQuotaAndHandlesUpstreamFailure(t *testing.T) {
	app := newTestApp(t)

	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Write([]byte("0123456789abcdef")) // 16 bytes
	}))
	defer upstream.Close()

	site, err := app.db.CreateSite("quota", freePort(t), upstream.URL, "", "direct", "[]", "infuse", 16, 0)
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { app.pm.StopSite(site.ID) })

	// First request succeeds and consumes the 16-byte quota.
	resp1, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/System/Info", site.ListenPort))
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	_ = mustReadBody(t, resp1)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, want 200", resp1.StatusCode)
	}

	// Second request hits quota gate with 403 without reaching upstream.
	resp2, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/System/Info", site.ListenPort))
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	body2 := mustReadBody(t, resp2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("quota exceeded status = %d body=%s, want 403", resp2.StatusCode, body2)
	}
	if !strings.Contains(body2, "traffic quota exceeded") {
		t.Fatalf("quota body = %q", body2)
	}
	if upstreamHits != 1 {
		t.Fatalf("upstreamHits = %d, want 1", upstreamHits)
	}

	// Upstream failure returns 502 Bad Gateway with JSON error body.
	deadPort := freePort(t)
	deadSite, err := app.db.CreateSite("dead-upstream", freePort(t), fmt.Sprintf("http://127.0.0.1:%d", deadPort), "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatalf("CreateSite dead: %v", err)
	}
	if err := app.pm.StartSite(*deadSite); err != nil {
		t.Fatalf("StartSite dead: %v", err)
	}
	t.Cleanup(func() { app.pm.StopSite(deadSite.ID) })

	resp3, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/System/Info", deadSite.ListenPort))
	if err != nil {
		t.Fatalf("GET dead upstream: %v", err)
	}
	body3 := mustReadBody(t, resp3)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadGateway {
		t.Fatalf("dead upstream status = %d body=%s, want 502", resp3.StatusCode, body3)
	}
	if !strings.Contains(body3, "upstream unavailable") {
		t.Fatalf("dead upstream body = %q", body3)
	}
}
