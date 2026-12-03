// SPDX-License-Identifier: FSL-1.1-Apache-2.0

package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/danielpang/dropway/internal/middleware"
	"github.com/danielpang/dropway/internal/quota"
	"github.com/danielpang/dropway/internal/sitebuild"
	"github.com/danielpang/dropway/services/api/internal/store"
)

func jsxBuildRouter(t *testing.T, a *API, userID, role string) http.Handler {
	return jsxBuildRouterWith(t, a, userID, role, newRateLimiter(30, 10, time.Minute))
}

func jsxBuildRouterWith(t *testing.T, a *API, userID, role string, limiter *rateLimiter) http.Handler {
	t.Cleanup(sitebuild.Cleanup) // remove the unpacked vendor dir the build leaves for reuse
	r := chi.NewRouter()
	r.Use(middleware.Auth(fakeVerifier{claims: claims(userID, "org_1", role)}))
	r.With(jsxBuildLimiter(limiter)).Post("/v1/sites/{id}/builds/jsx", a.BuildJSX)
	return r
}

func jsxBuildBody(filename, source string) string {
	b, _ := json.Marshal(jsxBuildRequest{Filename: filename, Source: source})
	return string(b)
}

func newJSXBuildAPI(allowMemberEdits bool) *API {
	fs := newFakeStore()
	fs.p2().members["owner_1"] = "member"
	fs.p2().members["member_2"] = "member"
	fs.sites["s1"] = store.Site{ID: "s1", OrgID: "org_1", Slug: "demo", OwnerUserID: "owner_1", AccessMode: "public", AllowMemberEdits: allowMemberEdits}
	return NewFull(quota.Unlimited{}, fs, nil, nil)
}

func TestBuildJSX_ReturnsSiteFiles(t *testing.T) {
	h := jsxBuildRouter(t, newJSXBuildAPI(false), "owner_1", "member")
	src := "import { useState } from \"react\";\nexport default function App() { const [n] = useState(1); return <p className=\"p-2\">{n}</p>; }\n"
	rr := do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx", jsxBuildBody("App.jsx", src))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	var resp jsxBuildResponse
	mustJSON(t, rr, &resp)
	got := map[string]siteFilePayload{}
	for _, f := range resp.Files {
		got[f.Path] = f
	}
	if got["index.html"].ContentType != "text/html; charset=utf-8" || got["App.jsx"].Content != src || got["App.jsx"].Encoding != "utf8" {
		t.Errorf("files = %+v", resp.Files)
	}
	if len(resp.Files) != 4 {
		t.Errorf("got %d files, want 4", len(resp.Files))
	}
}

func TestBuildJSX_ComponentErrorIs400(t *testing.T) {
	h := jsxBuildRouter(t, newJSXBuildAPI(false), "owner_1", "member")
	rr := do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx",
		jsxBuildBody("App.jsx", "import x from \"left-pad\";\nexport default () => <p>{x}</p>;\n"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"build_failed"`) || !strings.Contains(rr.Body.String(), `App.jsx:1:`) {
		t.Errorf("body = %s", rr.Body.String())
	}
}

func TestBuildJSX_RequiresSiteEditor(t *testing.T) {
	h := jsxBuildRouter(t, newJSXBuildAPI(false), "member_2", "member")
	rr := do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx", jsxBuildBody("App.jsx", "export default () => <p/>;\n"))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403: %s", rr.Code, rr.Body.String())
	}

	// With member edits allowed, the same member may build.
	h = jsxBuildRouter(t, newJSXBuildAPI(true), "member_2", "member")
	rr = do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx", jsxBuildBody("App.jsx", "export default () => <p/>;\n"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestBuildJSX_UnknownSiteIs404(t *testing.T) {
	h := jsxBuildRouter(t, newJSXBuildAPI(false), "owner_1", "member")
	rr := do(t, h, http.MethodPost, "/v1/sites/nope/builds/jsx", jsxBuildBody("App.jsx", "export default () => <p/>;\n"))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", rr.Code, rr.Body.String())
	}
}

func TestBuildJSX_RejectsUnknownFields(t *testing.T) {
	h := jsxBuildRouter(t, newJSXBuildAPI(false), "owner_1", "member")
	rr := do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx", `{"filename":"App.jsx","source":"x","extra":1}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rr.Code)
	}
}

func TestBuildJSX_RateLimited(t *testing.T) {
	h := jsxBuildRouterWith(t, newJSXBuildAPI(false), "owner_1", "member", newRateLimiter(1, 1, time.Minute))
	body := jsxBuildBody("App.jsx", "export default () => <p/>;\n")
	if rr := do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx", body); rr.Code != http.StatusOK {
		t.Fatalf("first build: %d %s", rr.Code, rr.Body.String())
	}
	rr := do(t, h, http.MethodPost, "/v1/sites/s1/builds/jsx", body)
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("second build: %d (Retry-After %q), want 429", rr.Code, rr.Header().Get("Retry-After"))
	}
}
