// SPDX-License-Identifier: FSL-1.1-Apache-2.0

// Package apiclient is a thin HTTP client the MCP server uses to perform
// control-plane WRITES through the Go API — create a site, change a site's access
// mode. It forwards the user's OAuth access token (the API is configured to accept
// the MCP audience), so every write reuses the API's authz (admin re-check), quota,
// edge-route projection, revocation, and audit. The API remains the single writer
// of the edge projection; the MCP server never writes it directly.
package apiclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/danielpang/dropway/internal/analytics"
	"github.com/danielpang/dropway/internal/contenttype"
	"github.com/danielpang/dropway/internal/manifest"
	"github.com/danielpang/dropway/services/mcp/internal/auth"
)

// Client calls the Go API over HTTP.
type Client struct {
	baseURL string
	http    *http.Client

	// uploadEndpoint, when set, is the object store's internally-reachable base
	// (scheme+host, e.g. http://minio:9000). Presigned blob URLs come back signed
	// against the BROWSER-facing public endpoint (e.g. http://localhost:9000),
	// which the MCP server — uploading server-side from inside the compose network
	// — can't reach. uploadBlob then dials this host instead while preserving the
	// original (signed) Host header. Nil → upload to the URL exactly as signed.
	uploadEndpoint *url.URL

	// emitter, when set, receives an `auth_rejected` event (step=forwarded_write)
	// every time the API answers a forwarded call with 401/403 — the exact hop
	// where "reads work but create_site 401s" lives. One hook here covers every
	// write tool (sites, deploys, access, skills, chats). Nil → no capture.
	emitter analytics.Emitter
}

// Option configures a Client.
type Option func(*Client)

// WithUploadEndpoint routes server-side blob uploads to an internally-reachable
// object-store base URL (scheme+host), preserving the presigned Host header so the
// SigV4 signature still verifies. A blank or unparseable value is ignored. See the
// Client.uploadEndpoint field for why this exists.
func WithUploadEndpoint(base string) Option {
	return func(c *Client) {
		base = strings.TrimSpace(base)
		if base == "" {
			return
		}
		if u, err := url.Parse(base); err == nil && u.Host != "" {
			c.uploadEndpoint = u
		}
	}
}

// WithAnalytics captures forwarded-call auth failures (API 401/403 responses) as
// `auth_rejected` events so the MCP→API bridge is debuggable from PostHog. A nil
// emitter is a no-op.
func WithAnalytics(e analytics.Emitter) Option {
	return func(c *Client) { c.emitter = e }
}

// New builds a Client for the API base URL (e.g. http://api:8080).
func New(baseURL string, opts ...Option) *Client {
	c := &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 15 * time.Second},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Site is the subset of the API's Site response the MCP tools surface.
type Site struct {
	ID         string `json:"id"`
	Slug       string `json:"slug"`
	AccessMode string `json:"access_mode"`
	URL        string `json:"url"`
}

// Error is a non-2xx API response, carrying the status and the API's error message
// (from the {message,code} body) so the MCP tool can relay a useful reason.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("api %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("api %d", e.Status)
}

// Me calls GET /v1/me under the given bearer credential and returns the resolved
// identity. Used by the MCP gate's API-key validator: presenting a dw_live_ key
// here runs the API's full fail-closed key policy (liveness, kill switch,
// creator-membership re-check, rate limits) without the MCP server reimplementing
// any of it.
func (c *Client) Me(ctx context.Context, token string) (userID, orgID string, err error) {
	var me struct {
		UserID string `json:"user_id"`
		OrgID  string `json:"org_id"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/me", token, nil, &me); err != nil {
		return "", "", err
	}
	return me.UserID, me.OrgID, nil
}

// CreateSite calls POST /v1/sites. accessMode "" lets the API inherit the org
// default; only "public"/"org_only" are valid at create (the API 400s otherwise).
func (c *Client) CreateSite(ctx context.Context, token, slug, accessMode string) (Site, error) {
	body := map[string]string{"slug": slug}
	if accessMode != "" {
		body["access_mode"] = accessMode
	}
	var site Site
	if err := c.do(ctx, http.MethodPost, "/v1/sites", token, body, &site); err != nil {
		return Site{}, err
	}
	return site, nil
}

// SetAccess calls PUT /v1/sites/{id}/access. password is only used for mode=password.
func (c *Client) SetAccess(ctx context.Context, token, siteID, mode, password string) error {
	body := map[string]string{"mode": mode}
	if password != "" {
		body["password"] = password
	}
	return c.do(ctx, http.MethodPut, "/v1/sites/"+siteID+"/access", token, body, nil)
}

// --- deploy -----------------------------------------------------------------

// DeployFile is one file to publish: its served path + raw bytes (+ optional
// content type, inferred from the extension when empty).
type DeployFile struct {
	Path        string
	Data        []byte
	ContentType string
}

// DeployResult summarizes a completed deploy.
type DeployResult struct {
	VersionID     string
	LiveURL       string
	FilesUploaded int
	Published     bool
}

type manifestFile struct {
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type,omitempty"`
}

// Deploy runs the full server-side deploy loop through the API under the user's
// token: prepare (manifest → missing blobs + presigned PUT URLs) → upload the
// missing blobs directly to the object store → finalize (the API re-hashes every
// blob + verifies the digest) → publish (the API flips the live pointer and writes
// the edge projection). Set publish=false to stage a version without going live.
func (c *Client) Deploy(ctx context.Context, token, siteID string, files []DeployFile, publish bool) (DeployResult, error) {
	if len(files) == 0 {
		return DeployResult{}, fmt.Errorf("deploy: no files")
	}

	// Build the manifest + the sha→bytes map, and the digest input (path+sha only).
	mf := make([]manifestFile, 0, len(files))
	digestFiles := make([]manifest.File, 0, len(files))
	bySHA := map[string][]byte{}
	for _, f := range files {
		sum := sha256.Sum256(f.Data)
		sha := hex.EncodeToString(sum[:])
		ct := f.ContentType
		if ct == "" {
			ct = contenttype.ForPath(f.Path)
		}
		mf = append(mf, manifestFile{Path: f.Path, SHA256: sha, Size: int64(len(f.Data)), ContentType: ct})
		digestFiles = append(digestFiles, manifest.File{Path: f.Path, SHA256: sha})
		bySHA[sha] = f.Data
	}
	digest := manifest.Digest(digestFiles)

	// 1) prepare → which blobs are missing + where to PUT them.
	var prep struct {
		Missing []string          `json:"missing"`
		Uploads map[string]string `json:"uploads"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/sites/"+siteID+"/deployments/prepare", token,
		map[string]any{"manifest": mf}, &prep); err != nil {
		return DeployResult{}, err
	}

	// 2) upload each missing blob to its presigned URL (raw PUT, URL is the credential).
	for _, sha := range prep.Missing {
		url := prep.Uploads[sha]
		if url == "" {
			return DeployResult{}, fmt.Errorf("deploy: no upload URL for blob %s", sha)
		}
		if err := c.uploadBlob(ctx, url, bySHA[sha]); err != nil {
			return DeployResult{}, fmt.Errorf("deploy: upload %s: %w", sha, err)
		}
	}

	// 3) finalize → the API verifies bytes + digest and records the version.
	var fin struct {
		VersionID string `json:"version_id"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/sites/"+siteID+"/deployments", token,
		map[string]any{"manifest": mf, "digest": digest}, &fin); err != nil {
		return DeployResult{}, err
	}

	res := DeployResult{VersionID: fin.VersionID, FilesUploaded: len(prep.Missing)}
	if !publish {
		return res, nil
	}

	// 4) publish → flip the live pointer + write the edge projection.
	var pub struct {
		LiveURL string `json:"live_url"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/sites/"+siteID+"/publish", token,
		map[string]string{"version_id": fin.VersionID}, &pub); err != nil {
		return DeployResult{}, err
	}
	res.LiveURL = pub.LiveURL
	res.Published = true
	return res, nil
}

// --- skills -------------------------------------------------------------------

// SkillInfo is the subset of the API's skill response the MCP tools use.
type SkillInfo struct {
	ID    string `json:"id"`
	Slug  string `json:"slug"`
	Title string `json:"title"`
}

// FileUpload is one skill file to upload: its path + raw bytes (+ optional
// content type, inferred from the extension when empty).
type FileUpload struct {
	Path        string
	Content     []byte
	ContentType string
}

// UploadResult summarizes a finalized skill upload.
type UploadResult struct {
	VersionID string
	VersionNo int32
	// Warnings are the API's non-fatal advisories (e.g. unparseable SKILL.md
	// frontmatter).
	Warnings []string
}

// CreateSkill calls POST /v1/skills. folders are folder IDs the skill joins
// immediately (optional); a duplicate slug surfaces as the API's 400.
func (c *Client) CreateSkill(ctx context.Context, token, slug, title string, folders []string) (SkillInfo, error) {
	body := map[string]any{"slug": slug}
	if title != "" {
		body["title"] = title
	}
	if len(folders) > 0 {
		body["folders"] = folders
	}
	var resp struct {
		Skill SkillInfo `json:"skill"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/skills", token, body, &resp); err != nil {
		return SkillInfo{}, err
	}
	return resp.Skill, nil
}

// SetSkillFolders calls PUT /v1/skills/{id}/folders, replacing the skill's folder
// memberships with the given folder IDs (owner/admin — the API re-checks the role).
// An empty/nil slice clears the skill's folders.
func (c *Client) SetSkillFolders(ctx context.Context, token, skillID string, folderIDs []string) error {
	folders := folderIDs
	if folders == nil {
		folders = []string{}
	}
	return c.do(ctx, http.MethodPut, "/v1/skills/"+skillID+"/folders", token, map[string]any{"folders": folders}, nil)
}

// UploadSkill runs the skill upload loop through the API under the user's
// token — the same prepare → presigned-PUT → finalize contract as Deploy, except
// finalize IS publish (skills are latest-only, no separate publish step).
func (c *Client) UploadSkill(ctx context.Context, token, skillID string, files []FileUpload) (UploadResult, error) {
	if len(files) == 0 {
		return UploadResult{}, fmt.Errorf("upload skill: no files")
	}

	// Build the manifest + the sha→bytes map, and the digest input (path+sha only).
	mf := make([]manifestFile, 0, len(files))
	digestFiles := make([]manifest.File, 0, len(files))
	bySHA := map[string][]byte{}
	for _, f := range files {
		sum := sha256.Sum256(f.Content)
		sha := hex.EncodeToString(sum[:])
		ct := f.ContentType
		if ct == "" {
			ct = contenttype.ForPath(f.Path)
		}
		mf = append(mf, manifestFile{Path: f.Path, SHA256: sha, Size: int64(len(f.Content)), ContentType: ct})
		digestFiles = append(digestFiles, manifest.File{Path: f.Path, SHA256: sha})
		bySHA[sha] = f.Content
	}
	digest := manifest.Digest(digestFiles)

	// 1) prepare → validates the skill rules, then which blobs are missing + where
	// to PUT them.
	var prep struct {
		Missing []string          `json:"missing"`
		Uploads map[string]string `json:"uploads"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/skills/"+skillID+"/uploads/prepare", token,
		map[string]any{"manifest": mf}, &prep); err != nil {
		return UploadResult{}, err
	}

	// 2) upload each missing blob to its presigned URL (raw PUT, URL is the credential).
	for _, sha := range prep.Missing {
		url := prep.Uploads[sha]
		if url == "" {
			return UploadResult{}, fmt.Errorf("upload skill: no upload URL for blob %s", sha)
		}
		if err := c.uploadBlob(ctx, url, bySHA[sha]); err != nil {
			return UploadResult{}, fmt.Errorf("upload skill: upload %s: %w", sha, err)
		}
	}

	// 3) finalize → the API verifies bytes + digest, records the version, and flips
	// the live pointer.
	var fin struct {
		VersionID string   `json:"version_id"`
		VersionNo int32    `json:"version_no"`
		Warnings  []string `json:"warnings"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/skills/"+skillID+"/uploads", token,
		map[string]any{"manifest": mf, "digest": digest}, &fin); err != nil {
		return UploadResult{}, err
	}
	return UploadResult{VersionID: fin.VersionID, VersionNo: fin.VersionNo, Warnings: fin.Warnings}, nil
}

// --- chats --------------------------------------------------------------------

// ChatActionMeta is the structured half of a kind="action" chat message
// (mirrors chatspec.ActionMeta; the API validates it).
type ChatActionMeta struct {
	Action string   `json:"action"`
	Tool   string   `json:"tool,omitempty"`
	Paths  []string `json:"paths,omitempty"`
}

// ChatMessage is one explicit message in a chat create/append payload.
type ChatMessage struct {
	Kind    string          `json:"kind,omitempty"`
	Role    string          `json:"role,omitempty"`
	Content string          `json:"content"`
	Meta    *ChatActionMeta `json:"meta,omitempty"`
}

// ChatImport is the API's shared ingest payload: a raw transcript export
// (normalized server-side) and/or explicit canonical messages.
type ChatImport struct {
	Transcript    string        `json:"transcript,omitempty"`
	Format        string        `json:"format,omitempty"`
	DeriveActions bool          `json:"derive_actions,omitempty"`
	Messages      []ChatMessage `json:"messages,omitempty"`
}

// ChatLogInfo is the subset of the API's chat_log response the MCP tools surface.
type ChatLogInfo struct {
	ID           string    `json:"id"`
	SiteID       *string   `json:"site_id,omitempty"`
	Title        string    `json:"title"`
	SourceTool   string    `json:"source_tool"`
	PanelEnabled bool      `json:"panel_enabled"`
	MessageCount int64     `json:"message_count"`
	CreatedAt    time.Time `json:"created_at"`
}

// ChatCreateResult summarizes a created chat log (+ its inline import, if any).
type ChatCreateResult struct {
	ChatLog  ChatLogInfo
	Appended int // messages stored by the inline import
	Pruned   int // oldest messages removed by the tier's rolling window
	Window   int // the window size that pruned (0 = unbounded)
	Dropped  int // transcript messages discarded by the import bound
}

// ChatAppendResult summarizes an append to an existing (or site-implied) log.
type ChatAppendResult struct {
	Appended int
	Pruned   int
	Window   int
	Dropped  int
}

// chatAppendResponse is the API's shared append response body.
type chatAppendResponse struct {
	Messages []json.RawMessage `json:"messages"`
	Pruned   int               `json:"pruned"`
	Window   int               `json:"window"`
	Dropped  int               `json:"dropped"`
}

// CreateChatLog calls POST /v1/chats: create a log — optionally attached to a
// site (siteID "" = unattached library entry) — seeded with the inline import.
func (c *Client) CreateChatLog(ctx context.Context, token, title, sourceTool, siteID string, imp ChatImport) (ChatCreateResult, error) {
	body := struct {
		Title      string `json:"title,omitempty"`
		SourceTool string `json:"source_tool,omitempty"`
		SiteID     string `json:"site_id,omitempty"`
		ChatImport
	}{Title: title, SourceTool: sourceTool, SiteID: siteID, ChatImport: imp}
	var resp struct {
		ChatLog  ChatLogInfo `json:"chat_log"`
		Appended int         `json:"appended"`
		Pruned   int         `json:"pruned"`
		Window   int         `json:"window"`
		Dropped  int         `json:"dropped"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/chats", token, body, &resp); err != nil {
		return ChatCreateResult{}, err
	}
	return ChatCreateResult{ChatLog: resp.ChatLog, Appended: resp.Appended,
		Pruned: resp.Pruned, Window: resp.Window, Dropped: resp.Dropped}, nil
}

// AppendChatMessages calls POST /v1/chats/{id}/messages, appending turns /
// action annotations (or a normalized transcript import) to an existing log.
func (c *Client) AppendChatMessages(ctx context.Context, token, chatID string, imp ChatImport) (ChatAppendResult, error) {
	var resp chatAppendResponse
	if err := c.do(ctx, http.MethodPost, "/v1/chats/"+chatID+"/messages", token, imp, &resp); err != nil {
		return ChatAppendResult{}, err
	}
	return ChatAppendResult{Appended: len(resp.Messages), Pruned: resp.Pruned,
		Window: resp.Window, Dropped: resp.Dropped}, nil
}

// AppendSiteChat calls POST /v1/sites/{siteID}/chat — the one-call agent flow
// that appends to the site's attached log, creating it first when absent.
func (c *Client) AppendSiteChat(ctx context.Context, token, siteID string, imp ChatImport) (ChatAppendResult, error) {
	var resp chatAppendResponse
	if err := c.do(ctx, http.MethodPost, "/v1/sites/"+siteID+"/chat", token, imp, &resp); err != nil {
		return ChatAppendResult{}, err
	}
	return ChatAppendResult{Appended: len(resp.Messages), Pruned: resp.Pruned,
		Window: resp.Window, Dropped: resp.Dropped}, nil
}

// uploadBlob PUTs raw bytes to a presigned URL. No Authorization (the URL is the
// credential) and no Content-Type (it's not part of the SigV4 signature) — matching
// the dashboard's browser upload.
//
// When an uploadEndpoint is configured (the self-host/compose case), the request is
// dialed at that internal host instead of the presigned URL's public host, while the
// original host is preserved as the Host header so the SigV4 `host` the API signed
// still verifies at the object store.
func (c *Client) uploadBlob(ctx context.Context, rawURL string, data []byte) error {
	target, signedHost := rawURL, ""
	if c.uploadEndpoint != nil {
		if u, err := url.Parse(rawURL); err == nil && u.Host != c.uploadEndpoint.Host {
			signedHost = u.Host // the host the presigned signature covers
			u.Scheme = c.uploadEndpoint.Scheme
			u.Host = c.uploadEndpoint.Host
			target = u.String()
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if signedHost != "" {
		req.Host = signedHost // sent as Host header; dial still uses target's host
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &Error{Status: resp.StatusCode, Message: "blob upload failed"}
	}
	return nil
}

// do issues a JSON request with the bearer token and decodes a 2xx JSON body into
// out (nil to ignore). Non-2xx → *Error with the API's message. A 401/403 answer
// is additionally captured as an `auth_rejected` analytics event
// (step=forwarded_write): the API refused the credential the MCP server forwarded
// — the exact hop where "reads work but writes 401" lives, and otherwise visible
// only in the tool result the agent sees.
func (c *Client) do(ctx context.Context, method, path, token string, body, out any) error {
	var reqBody io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 16 MiB: whole-site downloads (a 10 MiB inline budget) and component builds
	// return file bytes inline, JSON-escaped.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := ""
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil {
			msg = e.Message
			if msg == "" {
				msg = e.Error
			}
		}
		apiErr := &Error{Status: resp.StatusCode, Message: msg}
		// /v1/me is the gate's key-validation probe, not a forwarded write — its
		// rejection is captured by the gate itself as step=api_key_auth, so don't
		// double-report it under the wrong step here.
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) &&
			path != "/v1/me" {
			// The tool call's tenant, when the request came through the MCP auth gate.
			t, _ := auth.TenantFromContext(ctx)
			analytics.CaptureAuthRejected(ctx, c.emitter, analytics.AuthRejection{
				Surface: "mcp", Kind: "forwarded", Step: "forwarded_write",
				Reason: apiErr.Error(), Method: method, Path: path, OrgID: t.OrgID,
			})
		}
		return apiErr
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Read tools (site + skill content) — the MCP read tools call these so the API
// remains the SINGLE reader of the object store; the MCP server holds no S3/R2
// credentials of its own. All are member-level, RLS-scoped, and forward the
// caller's token exactly like the write tools.
// ---------------------------------------------------------------------------

// SiteFileMeta is one entry in a site's file listing.
type SiteFileMeta struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type,omitempty"`
	SHA256      string `json:"sha256"`
}

// FilePayload is one file's bytes: utf8 text inline or base64 (Encoding says
// which). ContentType is populated for site files; empty for skill files.
type FilePayload struct {
	Path        string `json:"path"`
	Content     string `json:"content"`
	Encoding    string `json:"encoding"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size,omitempty"` // raw bytes (site files); 0 for skill files
}

// ListSiteFiles calls GET /v1/sites/{id}/files.
func (c *Client) ListSiteFiles(ctx context.Context, token, siteID string) ([]SiteFileMeta, error) {
	var out struct {
		Files []SiteFileMeta `json:"files"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/sites/"+siteID+"/files", token, nil, &out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

// ReadSiteFile calls GET /v1/sites/{id}/files/content?path=…. A 404 (path not in
// the manifest) surfaces as an *Error{Status:404} the caller maps to not-found.
func (c *Client) ReadSiteFile(ctx context.Context, token, siteID, path string) (FilePayload, error) {
	var out FilePayload
	p := "/v1/sites/" + siteID + "/files/content?path=" + url.QueryEscape(path)
	if err := c.do(ctx, http.MethodGet, p, token, nil, &out); err != nil {
		return FilePayload{}, err
	}
	return out, nil
}

// SiteDownload is a whole site's inline files.
type SiteDownload struct {
	Slug      string        `json:"slug"`
	SiteID    string        `json:"site_id"`
	Files     []FilePayload `json:"files"`
	Truncated bool          `json:"truncated"`
}

// BuildJSX calls POST /v1/sites/{id}/builds/jsx: the API compiles one React
// component into the files of a static site (index.html, bundled assets and the
// source), ready to Deploy. A component error is an *Error with status 400 whose
// Message holds the compiler output.
func (c *Client) BuildJSX(ctx context.Context, token, siteID, filename, source string) ([]DeployFile, error) {
	var out struct {
		Files []FilePayload `json:"files"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/sites/"+siteID+"/builds/jsx", token,
		map[string]string{"filename": filename, "source": source}, &out); err != nil {
		return nil, err
	}
	files := make([]DeployFile, 0, len(out.Files))
	for _, f := range out.Files {
		data := []byte(f.Content)
		if f.Encoding == "base64" {
			b, err := base64.StdEncoding.DecodeString(f.Content)
			if err != nil {
				return nil, fmt.Errorf("build: file %q has invalid base64: %w", f.Path, err)
			}
			data = b
		}
		files = append(files, DeployFile{Path: f.Path, Data: data, ContentType: f.ContentType})
	}
	return files, nil
}

// DownloadSite calls GET /v1/sites/{id}/download.
func (c *Client) DownloadSite(ctx context.Context, token, siteID string) (SiteDownload, error) {
	var out SiteDownload
	if err := c.do(ctx, http.MethodGet, "/v1/sites/"+siteID+"/download", token, nil, &out); err != nil {
		return SiteDownload{}, err
	}
	return out, nil
}

// SkillDownload is one skill's inline files (the /skills/{id}/download shape,
// also the per-skill element of a folder download).
type SkillDownload struct {
	Slug      string        `json:"slug"`
	SkillID   string        `json:"skill_id"`
	Version   int32         `json:"version"`
	Files     []FilePayload `json:"files"`
	Truncated bool          `json:"truncated"`
}

// DownloadSkill calls GET /v1/skills/{id}/download.
func (c *Client) DownloadSkill(ctx context.Context, token, skillID string) (SkillDownload, error) {
	var out SkillDownload
	if err := c.do(ctx, http.MethodGet, "/v1/skills/"+skillID+"/download", token, nil, &out); err != nil {
		return SkillDownload{}, err
	}
	return out, nil
}

// SkillFolderDownload is a folder's bulk download: each skill inline (or marked
// Truncated when the response budget ran out) plus any server warnings.
type SkillFolderDownload struct {
	Skills   []SkillDownload `json:"skills"`
	Warnings []string        `json:"warnings"`
}

// DownloadSkillFolder calls GET /v1/skill-folders/{id}/download.
func (c *Client) DownloadSkillFolder(ctx context.Context, token, folderID string) (SkillFolderDownload, error) {
	var out SkillFolderDownload
	if err := c.do(ctx, http.MethodGet, "/v1/skill-folders/"+folderID+"/download", token, nil, &out); err != nil {
		return SkillFolderDownload{}, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Listing + chat reads — the MCP resolves a slug to an id by listing (it holds
// no DB of its own), and reads a site's attached chat through the API. All are
// member-level, RLS-scoped, and forward the caller's token.
// ---------------------------------------------------------------------------

// SiteSummary is one site in the org listing (GET /v1/sites).
type SiteSummary struct {
	ID               string  `json:"id"`
	Slug             string  `json:"slug"`
	AccessMode       string  `json:"access_mode"`
	CurrentVersionID *string `json:"current_version_id,omitempty"`
	LiveURL          string  `json:"live_url"`
}

// ListSites calls GET /v1/sites.
func (c *Client) ListSites(ctx context.Context, token string) ([]SiteSummary, error) {
	var out struct {
		Sites []SiteSummary `json:"sites"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/sites", token, nil, &out); err != nil {
		return nil, err
	}
	return out.Sites, nil
}

// SkillFolderRef is a folder a skill belongs to (embedded in SkillSummary).
type SkillFolderRef struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	IsPreset bool   `json:"is_preset"`
}

// SkillSummary is one skill in the org listing (GET /v1/skills).
type SkillSummary struct {
	ID               string           `json:"id"`
	Slug             string           `json:"slug"`
	Title            string           `json:"title"`
	Description      string           `json:"description"`
	OwnerID          string           `json:"owner_id"`
	IsSeeded         bool             `json:"is_seeded"`
	CurrentVersionID *string          `json:"current_version_id,omitempty"`
	SizeBytes        int64            `json:"size_bytes"`
	Version          int32            `json:"version"`
	Folders          []SkillFolderRef `json:"folders"`
	CreatedAt        time.Time        `json:"created_at"`
}

// ListSkills calls GET /v1/skills with the same filters the list_skills tool
// takes (query, folder slug, presets-only).
func (c *Client) ListSkills(ctx context.Context, token, query, folder string, presetsOnly bool) ([]SkillSummary, error) {
	q := url.Values{}
	if query != "" {
		q.Set("q", query)
	}
	if folder != "" {
		q.Set("folder", folder)
	}
	if presetsOnly {
		q.Set("presets", "true")
	}
	path := "/v1/skills"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out struct {
		Skills []SkillSummary `json:"skills"`
	}
	if err := c.do(ctx, http.MethodGet, path, token, nil, &out); err != nil {
		return nil, err
	}
	return out.Skills, nil
}

// SkillFolderSummary is one folder in the org listing (GET /v1/skill-folders).
type SkillFolderSummary struct {
	ID        string    `json:"id"`
	Slug      string    `json:"slug"`
	Title     string    `json:"title"`
	ItemCount int64     `json:"item_count"`
	CreatedAt time.Time `json:"created_at"`
}

// ListSkillFolders calls GET /v1/skill-folders.
func (c *Client) ListSkillFolders(ctx context.Context, token string) ([]SkillFolderSummary, error) {
	var out struct {
		Folders []SkillFolderSummary `json:"folders"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/skill-folders", token, nil, &out); err != nil {
		return nil, err
	}
	return out.Folders, nil
}

// ChatMessageDTO is one message in a site's chat log.
type ChatMessageDTO struct {
	Seq       int32           `json:"seq"`
	Role      string          `json:"role"`
	Kind      string          `json:"kind"`
	Content   string          `json:"content"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// SiteChat is a site's attached chat log plus its messages.
type SiteChat struct {
	ChatLog  ChatLogInfo      `json:"chat_log"`
	Messages []ChatMessageDTO `json:"messages"`
}

// GetSiteChat calls GET /v1/sites/{id}/chat.
func (c *Client) GetSiteChat(ctx context.Context, token, siteID string) (SiteChat, error) {
	var out SiteChat
	if err := c.do(ctx, http.MethodGet, "/v1/sites/"+siteID+"/chat", token, nil, &out); err != nil {
		return SiteChat{}, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Org memory ("your agent knows your company") — the memory tools call the
// API's /v1/ai/memories surface so search embedding, quota, RLS scoping, and
// audit all stay on the API (the MCP server never touches vectors itself).
// ---------------------------------------------------------------------------

// Memory is one org-memory entry as the API returns it.
type Memory struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Content    string   `json:"content"`
	SourceKind string   `json:"source_kind"`
	SourceTool string   `json:"source_tool,omitempty"`
	Pinned     bool     `json:"pinned"`
	Disabled   bool     `json:"disabled"`
	UpdatedAt  string   `json:"updated_at"`
	Distance   *float64 `json:"distance,omitempty"`
}

type memoryListResponse struct {
	Memories []Memory `json:"memories"`
}

// SearchMemory calls POST /v1/ai/memories/search: pinned entries + the top-k
// semantically closest memories for the query.
func (c *Client) SearchMemory(ctx context.Context, token, query string, k int) ([]Memory, error) {
	body := map[string]any{"query": query}
	if k > 0 {
		body["k"] = k
	}
	var out memoryListResponse
	if err := c.do(ctx, http.MethodPost, "/v1/ai/memories/search", token, body, &out); err != nil {
		return nil, err
	}
	return out.Memories, nil
}

// ListMemories calls GET /v1/ai/memories (curation order: pinned first, then
// most recently refreshed).
func (c *Client) ListMemories(ctx context.Context, token string, limit int) ([]Memory, error) {
	path := "/v1/ai/memories"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out memoryListResponse
	if err := c.do(ctx, http.MethodGet, path, token, nil, &out); err != nil {
		return nil, err
	}
	return out.Memories, nil
}

// AddMemory calls POST /v1/ai/memories. created=false means the content
// deduped against an existing entry (which was refreshed instead).
func (c *Client) AddMemory(ctx context.Context, token, content, kind, sourceTool string) (Memory, bool, error) {
	body := map[string]string{"content": content}
	if kind != "" {
		body["kind"] = kind
	}
	if sourceTool != "" {
		body["source_tool"] = sourceTool
	}
	var out struct {
		Memory  Memory `json:"memory"`
		Created bool   `json:"created"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/ai/memories", token, body, &out); err != nil {
		return Memory{}, false, err
	}
	return out.Memory, out.Created, nil
}

// GetJSON calls a read-only API path and returns the JSON body.
func (c *Client) GetJSON(ctx context.Context, token, path string) (json.RawMessage, error) {
	var out json.RawMessage
	if err := c.do(ctx, http.MethodGet, path, token, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
