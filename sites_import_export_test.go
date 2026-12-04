package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSitesPlaintextExportImportRoundTripPreservesAllFields(t *testing.T) {
	source := newTestApp(t)
	portA := freePort(t)
	portB := freePort(t)

	if _, err := source.db.CreateSite(
		"primary-cdn",
		portA,
		"https://emby-a.example.com:8920",
		"https://play-a.example.com",
		"redirect",
		`["https://edge1.example.com","https://edge2.example.com"]`,
		"web",
		1073741824,
		50,
	); err != nil {
		t.Fatalf("CreateSite A: %v", err)
	}
	if _, err := source.db.CreateSite(
		"minimal-site",
		portB,
		"http://127.0.0.1:8096",
		"",
		"direct",
		"[]",
		"client",
		0,
		0,
	); err != nil {
		t.Fatalf("CreateSite B: %v", err)
	}

	exportRR := httptest.NewRecorder()
	source.handleSitesExport(exportRR, httptest.NewRequest(http.MethodGet, "/api/sites/export", nil))
	if exportRR.Code != http.StatusOK {
		t.Fatalf("export status = %d body=%s", exportRR.Code, exportRR.Body.String())
	}
	if ct := exportRR.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	wantDisp := `attachment; filename="` + backupDownloadName + `"`
	if disp := exportRR.Header().Get("Content-Disposition"); disp != wantDisp {
		t.Fatalf("Content-Disposition = %q, want %q", disp, wantDisp)
	}

	var exported struct {
		Version string             `json:"version"`
		Sites   []ExportSiteRecord `json:"sites"`
	}
	if err := json.Unmarshal(exportRR.Body.Bytes(), &exported); err != nil {
		t.Fatalf("unmarshal export JSON: %v", err)
	}
	if exported.Version != backupFormatVersion {
		t.Fatalf("version = %q, want %q", exported.Version, backupFormatVersion)
	}
	if len(exported.Sites) != 2 {
		t.Fatalf("exported count = %d, want 2", len(exported.Sites))
	}
	if exported.Sites[1].StreamHosts == nil {
		t.Fatal("empty stream_hosts must serialize as [] instead of null")
	}

	dest := newTestApp(t)
	t.Cleanup(func() {
		sites, _ := dest.db.ListSites()
		for _, s := range sites {
			dest.pm.StopSite(s.ID)
		}
	})

	importRR := httptest.NewRecorder()
	dest.handleSitesImport(importRR, httptest.NewRequest(http.MethodPost, "/api/sites/import", bytes.NewReader(exportRR.Body.Bytes())))
	if importRR.Code != http.StatusOK {
		t.Fatalf("import status = %d body=%s", importRR.Code, importRR.Body.String())
	}
	importResp := decodeBody(t, importRR)
	if mustNumberValue(t, importResp, "created") != 2 || mustNumberValue(t, importResp, "skipped") != 0 {
		t.Fatalf("import response = %#v, want created=2 skipped=0", importResp)
	}

	restored, err := dest.db.ListSites()
	if err != nil {
		t.Fatalf("ListSites: %v", err)
	}
	if len(restored) != 2 {
		t.Fatalf("restored count = %d, want 2", len(restored))
	}

	gotA := restored[0]
	if gotA.Name != "primary-cdn" || gotA.ListenPort != portA || gotA.TargetURL != "https://emby-a.example.com:8920" ||
		gotA.PlaybackTargetURL != "https://play-a.example.com" || gotA.PlaybackMode != "redirect" ||
		gotA.StreamHosts != `["https://edge1.example.com","https://edge2.example.com"]` ||
		gotA.UAMode != "web" || gotA.TrafficQuota != 1073741824 || gotA.SpeedLimit != 50 {
		t.Fatalf("restored site A mismatch: %+v", gotA)
	}
	gotB := restored[1]
	if gotB.Name != "minimal-site" || gotB.ListenPort != portB || gotB.UAMode != "client" || gotB.StreamHosts != "[]" {
		t.Fatalf("restored site B mismatch: %+v", gotB)
	}
}

func TestHandleSitesImportMixedBatchSkipDetailsAndDefaults(t *testing.T) {
	app := newTestApp(t)
	t.Cleanup(func() {
		sites, _ := app.db.ListSites()
		for _, s := range sites {
			app.pm.StopSite(s.ID)
		}
	})

	port := freePort(t)
	payload := fmt.Sprintf(`{
		"version": "",
		"sites": [
			{"name": "defaulted", "listen_port": %d, "target_url": "http://127.0.0.1:8096"},
			{"name": "dup-port", "listen_port": %d, "target_url": "http://127.0.0.1:8097"},
			{"name": "", "listen_port": 18081, "target_url": "http://127.0.0.1:8096"},
			{"name": "no-port", "listen_port": 0, "target_url": "http://127.0.0.1:8096"},
			{"name": "no-target", "listen_port": 18082, "target_url": ""},
			{"name": "", "listen_port": 0, "target_url": ""}
		]
	}`, port, port)

	rr := httptest.NewRecorder()
	app.handleSitesImport(rr, httptest.NewRequest(http.MethodPost, "/api/sites/import", strings.NewReader(payload)))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Created      int          `json:"created"`
		Skipped      int          `json:"skipped"`
		SkippedItems []ImportSkip `json:"skipped_items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Created != 1 || resp.Skipped != 5 || len(resp.SkippedItems) != 5 {
		t.Fatalf("unexpected counts: %+v", resp)
	}

	wantSkips := []ImportSkip{
		{Name: "dup-port", ListenPort: port, Reason: "监听端口已被占用"},
		{Name: "", ListenPort: 18081, Reason: "缺少名称"},
		{Name: "no-port", ListenPort: 0, Reason: "缺少端口"},
		{Name: "no-target", ListenPort: 18082, Reason: "缺少回源 URL"},
		{Name: "", ListenPort: 0, Reason: "缺少名称、端口、回源 URL"},
	}
	for i, want := range wantSkips {
		got := resp.SkippedItems[i]
		if got != want {
			t.Errorf("skipped_items[%d] = %+v, want %+v", i, got, want)
		}
	}

	sites, err := app.db.ListSites()
	if err != nil {
		t.Fatalf("ListSites: %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("stored sites = %d, want 1", len(sites))
	}
	if sites[0].UAMode != "infuse" || sites[0].PlaybackMode != "direct" {
		t.Fatalf("defaults = ua:%q mode:%q, want infuse/direct", sites[0].UAMode, sites[0].PlaybackMode)
	}
}

func TestHandleSitesExportImportValidationAndMethods(t *testing.T) {
	app := newTestApp(t)

	// Export rejects POST.
	rrExportMethod := httptest.NewRecorder()
	app.handleSitesExport(rrExportMethod, httptest.NewRequest(http.MethodPost, "/api/sites/export", nil))
	if rrExportMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST export status = %d, want 405", rrExportMethod.Code)
	}

	// Import rejects GET.
	rrImportMethod := httptest.NewRecorder()
	app.handleSitesImport(rrImportMethod, httptest.NewRequest(http.MethodGet, "/api/sites/import", nil))
	if rrImportMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET import status = %d, want 405", rrImportMethod.Code)
	}

	// Import rejects empty sites array.
	rrEmpty := httptest.NewRecorder()
	app.handleSitesImport(rrEmpty, httptest.NewRequest(http.MethodPost, "/api/sites/import", strings.NewReader(`{"version":"streamdock-v1","sites":[]}`)))
	if rrEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty sites status = %d body=%s, want 400", rrEmpty.Code, rrEmpty.Body.String())
	}

	// Unit coverage for generic unique conflict and non-unique DB error messages.
	fullRec := ExportSiteRecord{Name: "x", ListenPort: 8080, TargetURL: "http://127.0.0.1:8096"}
	if got := importSkipReason(fullRec, errors.New("UNIQUE constraint failed: sites.name")); got != "与现有站点冲突" {
		t.Fatalf("generic unique reason = %q", got)
	}
	if got := importSkipReason(fullRec, errors.New("database is locked")); got != "database is locked" {
		t.Fatalf("passthrough error reason = %q", got)
	}
	if got := importSkipReason(fullRec, nil); got != "已跳过" {
		t.Fatalf("nil error reason = %q", got)
	}
}
