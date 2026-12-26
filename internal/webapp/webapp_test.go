package webapp

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func serve(handler http.Handler, method, target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(method, target, nil))
	return recorder
}

func TestWebAppServesFilesWithStrictCSP(t *testing.T) {
	handler := Handler()
	for path, wantType := range map[string]string{
		"/app/":                     "text/html",
		"/app/app.js":               "javascript",
		"/app/app.css":              "text/css",
		"/app/manifest.webmanifest": "application/manifest+json",
		"/app/icon-192.png":         "image/png",
	} {
		response := serve(handler, http.MethodGet, path)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, response.Code)
		}
		if got := response.Header().Get("Content-Type"); !strings.Contains(got, wantType) {
			t.Fatalf("%s content type = %q", path, got)
		}
		csp := response.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("%s CSP = %q", path, csp)
		}
	}
	if response := serve(handler, http.MethodPost, "/app/"); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", response.Code)
	}
	if response := serve(handler, http.MethodGet, "/app/missing.js"); response.Code != http.StatusNotFound {
		t.Fatalf("missing file status = %d", response.Code)
	}
	if response := serve(handler, http.MethodGet, "/app"); response.Code != http.StatusMovedPermanently || response.Header().Get("Location") != "/app/" {
		t.Fatalf("/app redirect = %d %q", response.Code, response.Header().Get("Location"))
	}
}

func TestIndexHasNoInlineScriptsOrStyles(t *testing.T) {
	body := serve(Handler(), http.MethodGet, "/app/").Body.String()
	for _, forbidden := range []string{"<script>", "<style", " style=", "onclick=", "onload=", "javascript:"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("index.html contains %q, which the CSP would block", forbidden)
		}
	}
}

func TestRootRedirectsOnlyRoot(t *testing.T) {
	handler := RedirectRoot()
	if response := serve(handler, http.MethodGet, "/"); response.Code != http.StatusFound || response.Header().Get("Location") != BasePath {
		t.Fatalf("root redirect = %d %q", response.Code, response.Header().Get("Location"))
	}
	if response := serve(handler, http.MethodGet, "/wp-admin"); response.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d", response.Code)
	}
}

func TestStaticFilesRevalidateWithETag(t *testing.T) {
	handler := Handler()
	first := serve(handler, http.MethodGet, "/app/app.js")
	etag := first.Header().Get("ETag")
	if etag == "" || first.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("headers = %v", first.Header())
	}
	request := httptest.NewRequest(http.MethodGet, "/app/app.js", nil)
	request.Header.Set("If-None-Match", etag)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotModified {
		t.Fatalf("revalidation status = %d", recorder.Code)
	}
	if serve(handler, http.MethodGet, "/app/").Header().Get("ETag") == "" {
		t.Fatal("index has no ETag")
	}
}

func TestEmbeddedAppIsCompleteAndConsistent(t *testing.T) {
	read := func(name string) string {
		contents, err := fs.ReadFile(static, "static/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return string(contents)
	}
	minimums := map[string]int{"index.html": 2000, "app.js": 20000, "viewer.js": 10000, "setup.js": 3000, "admin.js": 10000, "icons.js": 2000, "app.css": 2000, "manifest.webmanifest": 100}
	for name, minimum := range minimums {
		if size := len(read(name)); size < minimum {
			t.Fatalf("%s is %d bytes; an empty or truncated file would ship a blank app", name, size)
		}
	}
	if !strings.Contains(read("admin.js"), `recovery_kit_missing: "Thiếu bộ khôi phục đã mã hóa. Hãy chạy make recovery-kit trên máy chủ."`) {
		t.Error("admin.js does not tell admins how to fix a missing recovery kit")
	}
	page := read("index.html")
	icons := read("icons.js")
	uses := func(name, text, pattern string, defined func(string) bool) {
		for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
			if !defined(match[1]) {
				t.Errorf("%s uses %q, which does not exist", name, match[1])
			}
		}
	}
	isElement := func(id string) bool { return strings.Contains(page, `id="`+id+`"`) }
	isIcon := func(icon string) bool {
		return regexp.MustCompile(`(?m)^\s*"?` + regexp.QuoteMeta(icon) + `"?:`).MatchString(icons)
	}
	uses("index.html", page, `data-icon="([a-z-]+)"`, isIcon)
	for _, name := range []string{"app.js", "viewer.js", "setup.js", "admin.js"} {
		// app.js loads the admin panel when an admin opens it.
		if name != "admin.js" && !strings.Contains(page, `src="`+name+`"`) && !strings.Contains(page, `src="/app/`+name+`"`) {
			t.Errorf("index.html does not load %s", name)
		}
		script := read(name)
		uses(name, script, `\$\("([A-Za-z0-9-]+)"\)`, isElement)
		uses(name, script, `setIcon\("([A-Za-z0-9-]+)"`, isElement)
		uses(name, script, `(?:iconNode|actionButton)\("([a-z-]+)"`, isIcon)
		uses(name, script, `icon: "([a-z-]+)"`, isIcon)
	}
}
