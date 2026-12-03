// SPDX-License-Identifier: FSL-1.1-Apache-2.0

package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/danielpang/dropway/internal/httpx"
	"github.com/danielpang/dropway/internal/jsxbuild"
)

// ---------------------------------------------------------------------------
// POST /v1/sites/{id}/builds/jsx
// ---------------------------------------------------------------------------

// jsxBuildLimiter caps builds per user: a build costs up to a CPU-second and
// stores nothing, so it is the cheapest way to load the API. 30 a minute (burst
// 10) is far above a person deploying, and an agent iterating on a component.
// internal/jsxbuild separately caps how many builds run at once.
var jsxBuildLimiter = newRateLimiter(30, 10, 10*time.Minute)

type jsxBuildRequest struct {
	// Filename is the uploaded component's name, e.g. "App.jsx" or "chart.tsx".
	Filename string `json:"filename"`
	// Source is the component file's text.
	Source string `json:"source"`
}

type jsxBuildFile struct {
	Path        string `json:"path"`
	Content     string `json:"content"`
	ContentType string `json:"content_type"`
}

type jsxBuildResponse struct {
	Files []jsxBuildFile `json:"files"`
}

// BuildJSX compiles one React component file into the files of a static site
// (index.html, the bundled app, Tailwind and the source). It stores nothing: the
// caller deploys the returned files through prepare → upload → finalize like any
// other deploy. The CLI and MCP server run the same compiler (internal/jsxbuild)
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
	if ok, retry := jsxBuildLimiter.allow(t.OrgID + ":" + t.UserID); !ok {
		httpx.WriteRateLimited(w, retry, "rate_limited", "too many builds; retry after the indicated delay")
		return
	}

	var req jsxBuildRequest
	if err := decodeJSON(r, &req); err != nil {
		httpx.WriteError(w, fmt.Errorf("%w: %s", httpx.ErrBadRequest, err))
		return
	}

	files, err := jsxbuild.Build(req.Filename, []byte(req.Source))
	var buildErr *jsxbuild.Error
	if errors.As(err, &buildErr) {
		httpx.WriteJSON(w, http.StatusBadRequest, httpx.ErrorBody{Error: "build_failed", Message: buildErr.Error()})
		return
	}
	if err != nil {
		httpx.WriteError(w, err)
		return
	}

	resp := jsxBuildResponse{Files: make([]jsxBuildFile, 0, len(files))}
	for _, f := range files {
		resp.Files = append(resp.Files, jsxBuildFile{Path: f.Path, Content: string(f.Data), ContentType: f.ContentType})
	}
	logger(r).Info("jsx build", "site_id", siteID, "org_id", t.OrgID, "files", len(files))
	httpx.WriteJSON(w, http.StatusOK, resp)
}
