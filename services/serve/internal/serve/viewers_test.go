// SPDX-License-Identifier: FSL-1.1-Apache-2.0

package serve_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danielpang/dropway/internal/edgetoken"
	"github.com/danielpang/dropway/internal/storage"
	"github.com/danielpang/dropway/services/serve/internal/serve"
)

// publicHandler stages files for the public route and returns its handler.
func publicHandler(t *testing.T, files []fileSpec) http.Handler {
	t.Helper()
	store := storage.NewFake()
	stageVersion(t, store, files)
	return newHandler(fakeResolver{map[string]serve.Route{testHost: publicRoute()}}, store, nil, nil)
}

const htmlShortTTL = "public, max-age=60, must-revalidate"

// --- CSV/TSV viewer ----------------------------------------------------------

func TestPublic_RendersCSVAsViewerPage(t *testing.T) {
	source := "name,score\nAda,10\nGrace,\"1,000\"\n"
	h := publicHandler(t, []fileSpec{
		{path: "data/scores.csv", body: []byte(source), contentType: "text/csv; charset=utf-8"},
	})

	rec := doRequest(h, http.MethodGet, testHost, "/data/scores.csv", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	// Served as an HTML page (short-TTL HTML policy), not the recorded text/csv.
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != htmlShortTTL {
		t.Errorf("Cache-Control = %q, want %q", got, htmlShortTTL)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<!doctype html>",
		"<title>scores.csv</title>",
		"<thead><tr><th>name</th><th>score</th></tr></thead>",
		"<tr><td>Grace</td><td>1,000</td></tr>",
		`<p class="csv-meta">2 rows, 2 columns</p>`,
		`<pre id="csv-raw" hidden>name,score`,
		`id="csv-toggle"`,
		`id="csv-copy"`,
		`href="?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("viewer page missing %q; got:\n%s", want, body)
		}
	}
}

func TestPublic_RendersTSVCaseInsensitiveExtension(t *testing.T) {
	h := publicHandler(t, []fileSpec{
		{path: "REPORT.TSV", body: []byte("a\tb\n1\t2,3\n"), contentType: "text/tab-separated-values"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/REPORT.TSV", nil, "")
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want rendered HTML", got)
	}
	if !strings.Contains(rec.Body.String(), "<tr><td>1</td><td>2,3</td></tr>") {
		t.Errorf("TSV not split on tabs; got:\n%s", rec.Body.String())
	}
}

func TestPublic_CSVEscapesTenantCells(t *testing.T) {
	h := publicHandler(t, []fileSpec{
		{path: "x.csv", body: []byte("<script>alert(1)</script>\n\"<img src=x onerror=alert(1)>\"\n"), contentType: "text/csv"},
	})
	body := doRequest(h, http.MethodGet, testHost, "/x.csv", nil, "").Body.String()
	if strings.Contains(body, "<script>alert(1)") || strings.Contains(body, "<img src=x") {
		t.Fatalf("tenant markup reached the page unescaped:\n%s", body)
	}
	if !strings.Contains(body, "<th>&lt;script&gt;alert(1)&lt;/script&gt;</th>") {
		t.Errorf("escaped header cell missing; got:\n%s", body)
	}
}

func TestPublic_CSVRawQueryServesSource(t *testing.T) {
	source := "a,b\n1,2\n"
	h := publicHandler(t, []fileSpec{
		{path: "data.csv", body: []byte(source), contentType: "text/csv; charset=utf-8"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/data.csv?raw", nil, "")
	if got := rec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Errorf("Content-Type = %q, want the manifest's text/csv", got)
	}
	if rec.Body.String() != source {
		t.Errorf("body = %q, want raw source", rec.Body.String())
	}
}

func TestPublic_CSVOversizedServedRaw(t *testing.T) {
	// Just over the 1 MiB viewer cap → streamed raw, never buffered + rendered.
	big := "h\n" + strings.Repeat("x", 1024*1024)
	h := publicHandler(t, []fileSpec{
		{path: "big.csv", body: []byte(big), contentType: "text/csv; charset=utf-8"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/big.csv", nil, "")
	if got := rec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Errorf("Content-Type = %q, want raw text/csv", got)
	}
	if rec.Body.String() != big {
		t.Errorf("oversized CSV not served raw")
	}
}

// --- Lone viewable file served at the site root ------------------------------

func TestPublic_LoneHTMLServedAtRoot(t *testing.T) {
	for _, path := range []string{"report.html", "Report.HTM", "nested/page.html"} {
		t.Run(path, func(t *testing.T) {
			h := publicHandler(t, []fileSpec{
				{path: path, body: []byte("<h1>report</h1>"), contentType: "text/html; charset=utf-8"},
			})
			rec := doRequest(h, http.MethodGet, testHost, "/", nil, "")
			if rec.Code != http.StatusOK || rec.Body.String() != "<h1>report</h1>" {
				t.Fatalf("root should serve the lone page, got status=%d body=%q", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Errorf("Content-Type = %q, want the manifest's text/html", got)
			}
			// Treated as an HTML entry document: short TTL, never immutable.
			if got := rec.Header().Get("Cache-Control"); got != htmlShortTTL {
				t.Errorf("Cache-Control = %q, want %q", got, htmlShortTTL)
			}
			// Its own URL keeps working.
			own := doRequest(h, http.MethodGet, testHost, "/"+path, nil, "")
			if own.Code != http.StatusOK || own.Body.String() != "<h1>report</h1>" {
				t.Errorf("/%s: status=%d body=%q", path, own.Code, own.Body.String())
			}
		})
	}
}

func TestPublic_LoneMarkdownServedAtRootThroughViewer(t *testing.T) {
	source := "# Notes\n\nhello"
	h := publicHandler(t, []fileSpec{
		{path: "notes.md", body: []byte(source), contentType: "text/markdown; charset=utf-8"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/", nil, "")
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want the rendered viewer", got)
	}
	if !strings.Contains(rec.Body.String(), "<h1>Notes</h1>") || strings.Contains(rec.Body.String(), "Index of /") {
		t.Errorf("root should render notes.md, got:\n%s", rec.Body.String())
	}
	// The viewer's "?raw=1" link resolves against "/" — it must serve the source.
	raw := doRequest(h, http.MethodGet, testHost, "/?raw=1", nil, "")
	if got := raw.Header().Get("Content-Type"); got != "text/markdown; charset=utf-8" {
		t.Errorf("/?raw Content-Type = %q, want text/markdown", got)
	}
	if raw.Body.String() != source {
		t.Errorf("/?raw body = %q, want the source", raw.Body.String())
	}
}

func TestPublic_LoneCSVServedAtRootThroughViewer(t *testing.T) {
	h := publicHandler(t, []fileSpec{
		{path: "data.csv", body: []byte("a,b\n1,2\n"), contentType: "text/csv; charset=utf-8"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/", nil, "")
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want the rendered viewer", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != htmlShortTTL {
		t.Errorf("Cache-Control = %q, want %q", got, htmlShortTTL)
	}
	if !strings.Contains(rec.Body.String(), "<tr><td>1</td><td>2</td></tr>") {
		t.Errorf("root should render data.csv, got:\n%s", rec.Body.String())
	}
	// HEAD reports the rendered page's headers without a body.
	head := doRequest(h, http.MethodHead, testHost, "/", nil, "")
	if head.Body.Len() != 0 || head.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("HEAD /: body=%q Content-Type=%q", head.Body.String(), head.Header().Get("Content-Type"))
	}
}

func TestPublic_LoneOversizedCSVAtRootServedRaw(t *testing.T) {
	big := "h\n" + strings.Repeat("x", 1024*1024)
	h := publicHandler(t, []fileSpec{
		{path: "big.csv", body: []byte(big), contentType: "text/csv; charset=utf-8"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/", nil, "")
	if got := rec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" || rec.Body.String() != big {
		t.Errorf("oversized lone CSV should stream raw at /, got Content-Type=%q", got)
	}
}

func TestPublic_RootKeepsListingUnlessLoneViewableFile(t *testing.T) {
	cases := map[string][]fileSpec{
		"lone non-page file": {
			{path: "photo.png", body: []byte("png"), contentType: "image/png"},
		},
		"lone plain text": {
			{path: "notes.txt", body: []byte("hi"), contentType: "text/plain"},
		},
		"two pages": {
			{path: "a.html", body: []byte("a"), contentType: "text/html"},
			{path: "b.csv", body: []byte("b"), contentType: "text/csv"},
		},
		"page plus asset": {
			{path: "report.html", body: []byte("r"), contentType: "text/html"},
			{path: "logo.png", body: []byte("png"), contentType: "image/png"},
		},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			rec := doRequest(publicHandler(t, files), http.MethodGet, testHost, "/", nil, "")
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Index of /") {
				t.Errorf("want the root listing, got status=%d body=%q", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPublic_LonePageOnlyAppliesToRoot(t *testing.T) {
	h := publicHandler(t, []fileSpec{
		{path: "docs/report.html", body: []byte("r"), contentType: "text/html"},
	})
	// A subdirectory request still lists (the lone-page rule is for "/" only).
	rec := doRequest(h, http.MethodGet, testHost, "/docs/", nil, "")
	if !strings.Contains(rec.Body.String(), "Index of /docs/") {
		t.Errorf("/docs/ should list, got status=%d body=%q", rec.Code, rec.Body.String())
	}
	// An unrelated miss still 404s.
	if rec := doRequest(h, http.MethodGet, testHost, "/missing", nil, ""); rec.Code != http.StatusNotFound {
		t.Errorf("/missing status = %d, want 404", rec.Code)
	}
}

func TestPublic_LoneCustom404IsNotServedAtRoot(t *testing.T) {
	// A site whose only file is 404.html has opted into custom miss handling: the
	// root is a miss that serves that page with a 404 status, as before.
	h := publicHandler(t, []fileSpec{
		{path: "404.html", body: []byte("<h1>gone</h1>"), contentType: "text/html"},
	})
	rec := doRequest(h, http.MethodGet, testHost, "/", nil, "")
	if rec.Code != http.StatusNotFound || rec.Body.String() != "<h1>gone</h1>" {
		t.Errorf("want custom 404, got status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestGated_LoneCSVAtRootIsPrivate(t *testing.T) {
	store := storage.NewFake()
	stageVersion(t, store, []fileSpec{
		{path: "data.csv", body: []byte("a\n1\n"), contentType: "text/csv"},
	})
	h, s := gatedHandler(t, edgetoken.ModeOrgOnly, store)

	// Without a token the gate redirects; the lone page is never exposed.
	if rec := doRequest(h, http.MethodGet, testHost, "/", nil, ""); rec.Code != http.StatusFound {
		t.Fatalf("no cookie: status = %d, want 302", rec.Code)
	}
	tok := mint(t, s, testHost, testSiteID, edgetoken.ModeOrgOnly, time.Minute)
	rec := doRequest(h, http.MethodGet, testHost, "/", nil, tok)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<tr><td>1</td></tr>") {
		t.Fatalf("authed root should render data.csv, got status=%d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-store, max-age=0, must-revalidate" {
		t.Errorf("gated Cache-Control = %q", got)
	}
}
