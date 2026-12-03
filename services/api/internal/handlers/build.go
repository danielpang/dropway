// SPDX-License-Identifier: FSL-1.1-Apache-2.0

package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/danielpang/dropway/internal/httpx"
	"github.com/danielpang/dropway/internal/sitebuild"
)

// ---------------------------------------------------------------------------
// POST /v1/sites/{id}/builds/jsx
// ---------------------------------------------------------------------------

// JSXBuildLimiter caps builds per user: a build costs up to a CPU-second and
// stores nothing, so it is the cheapest way to load the API. 30 a minute (burst
// 10) is far above a person deploying, and an agent iterating on a file.
// internal/sitebuild separately caps how many builds run at once.
func JSXBuildLimiter() func(http.Handler) http.Handler {
	return jsxBuildLimiter(newRateLimiter(30, 10, 10*time.Minute))
}

func jsxBuildLimiter(limiter *rateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if t, ok := tenant(r.Context()); ok {
				if allowed, retry := limiter.allow(t.OrgID + ":" + t.UserID); !allowed {
					httpx.WriteRateLimited(w, retry, "rate_limited", "too many builds; retry after the indicated delay")
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

type jsxBuildRequest struct {
	// Filename is the uploaded file's name, e.g. "App.jsx", "chart.tsx" or
	// "flow.mmd".
	Filename string `json:"filename"`
	// Source is the file's text.
	Source string `json:"source"`
}

type jsxBuildResponse struct {
	Files []siteFilePayload `json:"files"`
}

// BuildJSX builds one React component or Mermaid diagram file into the files of
// a static site (see internal/sitebuild.Build). The path and name predate
// diagrams and stay for compatibility. It stores nothing: the
// caller deploys the returned files through prepare → upload → finalize like any
// other deploy. The CLI and MCP server run the same compiler (internal/sitebuild)
// in-process; this endpoint exists for the dashboard, which cannot.
//
// It is site-scoped and runs the same guards as a deploy, so only someone who
// can deploy to the site can spend the build's CPU.
func (a *API) BuildJSX(w http.ResponseWriter, r *http.Request) {
	t, ok := tenant(r.Context())
	if !ok {
		httpx.WriteError(w, wrapUnauthorized())
		return
	}
	if !a.requireStore(w) {
		return
	}
	siteID := chi.URLParam(r, "id")
	site, err := a.Store.GetSite(r.Context(), t, siteID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !a.requireSiteEditor(w, r, t, site) {
		return
	}
	if !a.allowProjectSiteContentMutation(w, r, t, siteID) {
		return
	}

	var req jsxBuildRequest
	if err := decodeJSON(r, &req); err != nil {
		httpx.WriteError(w, fmt.Errorf("%w: %s", httpx.ErrBadRequest, err))
		return
	}

	files, err := sitebuild.Build(req.Filename, []byte(req.Source))
	var buildErr *sitebuild.Error
	if errors.As(err, &buildErr) {
		httpx.WriteJSON(w, http.StatusBadRequest, httpx.ErrorBody{Error: "build_failed", Message: buildErr.Error()})
		return
	}
	if err != nil {
		httpx.WriteError(w, err)
		return
	}

	resp := jsxBuildResponse{Files: make([]siteFilePayload, 0, len(files))}
	for _, f := range files {
		content, encoding := encodeFileContent(f.Data)
		resp.Files = append(resp.Files, siteFilePayload{
			Path: f.Path, Content: content, Encoding: encoding, ContentType: f.ContentType, Size: int64(len(f.Data)),
		})
	}
	logger(r).Info("jsx build", "site_id", siteID, "org_id", t.OrgID, "files", len(files))
	httpx.WriteJSON(w, http.StatusOK, resp)
}
