package main

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var rawEmail = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

// Google requires a public privacy policy URL before an OAuth app can leave
// Testing. Without an explicit route /privacy would fall through to the SPA shell.
func TestPrivacyPageIsServedAtPrivacy(t *testing.T) {
	a := newTestApp(t)
	for _, accept := range []string{"text/html,application/xhtml+xml", ""} {
		r := httptest.NewRequest("GET", "/privacy", nil)
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("Accept %q: status %d, want 200", accept, w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, "<h1>Privacy Policy</h1>") || strings.Contains(body, `id="app"`) {
			t.Fatalf("Accept %q: /privacy did not serve privacy.html (got the SPA shell or something else)", accept)
		}
		if got := w.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("Accept %q: Content-Type = %q", accept, got)
		}
		if w.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("Accept %q: /privacy is served without a CSP", accept)
		}
		// The CSP only hashes index.html's inline script, so this page must have none.
		if inlineScript.MatchString(body) {
			t.Error("privacy.html has an inline <script>; the CSP would block it")
		}
		// Cloudflare's Email Address Obfuscation rewrites a literal user@host into
		// "[email protected]" plus a script, so the contact would vanish for crawlers
		// and readers without JavaScript. The address must be entity-encoded.
		if rawEmail.MatchString(body) {
			t.Error("privacy.html contains a literal email address; encode the @ as &#64;")
		}
		// Even with the @ encoded, Cloudflare rewrites a mailto: href into
		// /cdn-cgi/l/email-protection and injects a script; keep the address as plain text.
		if strings.Contains(body, "mailto:") {
			t.Error("privacy.html contains a mailto: link; Cloudflare rewrites it, show plain text instead")
		}
		if !strings.Contains(body, "kopisaathujan&#64;gmail.com") {
			t.Error("privacy.html lost its contact address")
		}
	}
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, httptest.NewRequest("POST", "/privacy", nil))
	if w.Code == 200 {
		t.Errorf("POST /privacy returned 200; only GET and HEAD may serve the page")
	}
}
