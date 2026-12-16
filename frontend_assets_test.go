package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestEmbeddedFrontendJSSyntax(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found in PATH; skipping JS syntax parse check")
	}

	script := `
const fs = require("fs"), vm = require("vm");
for (const fname of ["admin.html", "index.html", "sw.js"]) {
  const txt = fs.readFileSync(fname, "utf8");
  const scripts = fname.endsWith(".js")
    ? [txt]
    : [...txt.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/g)].map(m => m[1]).filter(s => s.trim());
  if (scripts.length === 0) throw new Error("No JS found in " + fname);
  for (let i = 0; i < scripts.length; i++) {
    new vm.Script(scripts[i], { filename: fname + "#script" + i });
  }
}
`
	cmd := exec.Command(nodePath, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Embedded JS syntax check failed: %v\n%s", err, string(out))
	}
}

func TestManifestAndServiceWorkerInvariants(t *testing.T) {
	rawManifest, err := appFS.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf map[string]any
	if err := json.Unmarshal(rawManifest, &mf); err != nil {
		t.Fatalf("invalid manifest.json: %v", err)
	}
	for _, field := range []string{"name", "short_name", "start_url", "display", "icons"} {
		if mf[field] == nil {
			t.Errorf("manifest.json missing required field %q", field)
		}
	}

	rawSW, err := appFS.ReadFile("sw.js")
	if err != nil {
		t.Fatalf("read sw.js: %v", err)
	}
	sw := string(rawSW)
	requiredSnippets := []string{
		`url.origin !== self.location.origin`,
		`url.protocol !== "http:" && url.protocol !== "https:"`,
		`url.pathname === "/sw.js"`,
		`event.waitUntil(`,
		`rootResp || new Response("Offline"`,
	}
	for _, req := range requiredSnippets {
		if !strings.Contains(sw, req) {
			t.Errorf("sw.js missing hardened invariant %q", req)
		}
	}
	if strings.Contains(sw, `"/index.html"`) {
		t.Errorf("sw.js should not duplicate-cache /index.html alongside /")
	}
}

func TestFrontendXSSAndContractInvariants(t *testing.T) {
	rawIdx, err := appFS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	idx := string(rawIdx)

	// showToast must use textContent (not innerHTML) and include aria-live
	toastIdx := strings.Index(idx, "function showToast(")
	if toastIdx < 0 {
		t.Fatalf("showToast not found in index.html")
	}
	toastBody := idx[toastIdx:min(len(idx), toastIdx+900)]
	if strings.Contains(toastBody, ".innerHTML") {
		t.Errorf("showToast must NOT use innerHTML (zero-click XSS regression)")
	}
	if !strings.Contains(toastBody, "textContent") || !strings.Contains(toastBody, "aria-live") {
		t.Errorf("showToast must use textContent and aria-live")
	}

	// Required frontend hardening & UI polish hooks
	for _, needle := range []string{
		"function sanitizeColor(",
		"function safeWsSend(",
		"function updateStreakUI()",
		`hiddenInput.addEventListener("input"`,
		`type: "watch_global_angel"`,
		`if (msg.type === "spectator_state")`,
		`const demonEffectTimers = [];`,
		`document.querySelectorAll(".modal-backdrop.open")`,
		`document.createDocumentFragment()`,
		`translate3d(`,
		`id="btnFontSmaller"`,
		`id="jumpQuickInput"`,
		`id="btnExperienceMode"`,
		`body.simple-mode`,
		`ui_experience_mode`,
		`function saveOfflineVerseCache(`,
		`function loadOfflineVerseCache(`,
		`function renderOfflineCachedVerse(`,
	} {
		if !strings.Contains(idx, needle) {
			t.Errorf("index.html missing expected contract/hardening snippet %q", needle)
		}
	}

	// Ensure admin.html strips csrf_token on export and sends X-CSRF-Token on logout
	rawAdm, err := appFS.ReadFile("admin.html")
	if err != nil {
		t.Fatalf("read admin.html: %v", err)
	}
	adm := string(rawAdm)
	for _, needle := range []string{
		`delete sanitized.csrf_token;`,
		`"X-CSRF-Token": csrfToken`,
		`minlength="12"`,
		`if (document.hidden || dashboardInFlight) return;`,
	} {
		if !strings.Contains(adm, needle) {
			t.Errorf("admin.html missing expected hardening snippet %q", needle)
		}
	}
}

func TestPublicHTTPHeadersAndStaticExposureBoundaries(t *testing.T) {
	mux := http.NewServeMux()
	fileServer := http.FileServer(http.FS(publicFS{appFS}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com data:; img-src 'self' data: blob:; connect-src 'self' ws: wss:; base-uri 'self'; frame-ancestors 'self'")
		fileServer.ServeHTTP(w, r)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte("ok"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Root page serves 200 with security headers
	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 on /, got %d", res.StatusCode)
	}
	for _, hdr := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Content-Security-Policy"} {
		if res.Header.Get(hdr) == "" {
			t.Errorf("Expected security header %q on /", hdr)
		}
	}

	// 2. manifest.json and logo.svg are publicly allowed
	for _, allowed := range []string{"/manifest.json", "/logo.svg", "/sw.js", "/health"} {
		r, err := http.Get(srv.URL + allowed)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Errorf("Expected 200 on %s, got %d", allowed, r.StatusCode)
		}
	}

	// 3. admin.html and raw Bible/guide JSON files must be 404 via publicFS
	for _, blocked := range []string{"/admin.html", "/kjv.json", "/esv.json", "/book_guides.json", "/book_guides_es.json"} {
		r, err := http.Get(srv.URL + blocked)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Errorf("Expected 404 on blocked asset %s, got %d", blocked, r.StatusCode)
		}
	}
}
