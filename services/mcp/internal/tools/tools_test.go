// SPDX-License-Identifier: FSL-1.1-Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danielpang/dropway/internal/sitebuild"
	"github.com/danielpang/dropway/services/mcp/internal/apiclient"
	"github.com/danielpang/dropway/services/mcp/internal/store"
)

func ptr(s string) *string { return &s }

const readTok = "tok-read"

// --- fakes ------------------------------------------------------------------

// fakeAPI records the control-plane calls the tools make and serves canned
// responses. It is the tools' ONLY backing dependency: listing + slug→id
// resolution, content reads, and writes all go through it.
type fakeAPI struct {
	createToken, createSlug, createMode string
	createResp                          apiclient.Site
	createErr                           error

	setToken, setSiteID, setMode, setPassword string
	setErr                                    error

	deployToken, deploySiteID string
	deployFiles               []apiclient.DeployFile
	deployPublish             bool
	deployResp                apiclient.DeployResult
	deployErr                 error

	buildFilename string

	createSkillToken, createSkillSlug, createSkillTitle string
	createSkillFolders                                  []string
	createSkillResp                                     apiclient.SkillInfo
	createSkillErr                                      error

	uploadToken, uploadSkillID string
	uploadFiles                []apiclient.FileUpload
	uploadResp                 apiclient.UploadResult
	uploadErr                  error

	setFoldersToken, setFoldersSkillID string
	setFoldersIDs                      []string
	setFoldersCalls                    int
	setFoldersErr                      error

	chatCreateToken, chatCreateTitle, chatCreateSource, chatCreateSiteID string
	chatCreateImport                                                     apiclient.ChatImport
	chatCreateResp                                                       apiclient.ChatCreateResult
	chatCreateErr                                                        error

	chatAppendToken, chatAppendID string
	chatAppendImport              apiclient.ChatImport
	chatAppendResp                apiclient.ChatAppendResult
	chatAppendErr                 error

	siteChatToken, siteChatSiteID string
	siteChatImport                apiclient.ChatImport
	siteChatResp                  apiclient.ChatAppendResult
	siteChatErr                   error

	memSearchToken, memSearchQuery string
	memSearchK                     int
	memSearchResp                  []apiclient.Memory
	memSearchErr                   error

	memListToken string
	memListLimit int
	memListResp  []apiclient.Memory
	memListErr   error

	memAddToken, memAddContent, memAddKind, memAddSource string
	memAddResp                                           apiclient.Memory
	memAddCreated                                        bool
	memAddErr                                            error

	// content reads (site + skill files) — recorded args + canned responses.
	readToken                 string
	lastSiteID, lastReadPath  string
	lastSkillID, lastFolderID string
	listSiteFilesResp         []apiclient.SiteFileMeta
	listSiteFilesErr          error
	readSiteFileResp          apiclient.FilePayload
	readSiteFileErr           error
	downloadSiteResp          apiclient.SiteDownload
	downloadSiteErr           error
	downloadSkillResp         apiclient.SkillDownload
	downloadSkillErr          error
	downloadFolderResp        apiclient.SkillFolderDownload
	downloadFolderErr         error

	// listing + chat reads (slug→id resolution goes through these).
	listSitesResp        []apiclient.SiteSummary
	listSitesErr         error
	listSkillsResp       []apiclient.SkillSummary
	listSkillsErr        error
	listSkillsQuery      string
	listSkillsFolder     string
	listSkillsPresets    bool
	listSkillFoldersResp []apiclient.SkillFolderSummary
	listSkillFoldersErr  error
	getSiteChatResp      apiclient.SiteChat
	getSiteChatErr       error
	getSiteChatSiteID    string
	jsonPath             string
	jsonDoc              json.RawMessage
	jsonErr              error
}

func (f *fakeAPI) ListSites(_ context.Context, token string) ([]apiclient.SiteSummary, error) {
	f.readToken = token
	return f.listSitesResp, f.listSitesErr
}
func (f *fakeAPI) GetJSON(_ context.Context, token, path string) (json.RawMessage, error) {
	f.readToken = token
	f.jsonPath = path
	return f.jsonDoc, f.jsonErr
}
func (f *fakeAPI) ListSkills(_ context.Context, token, query, folder string, presetsOnly bool) ([]apiclient.SkillSummary, error) {
	f.readToken, f.listSkillsQuery, f.listSkillsFolder, f.listSkillsPresets = token, query, folder, presetsOnly
	return f.listSkillsResp, f.listSkillsErr
}
func (f *fakeAPI) ListSkillFolders(_ context.Context, token string) ([]apiclient.SkillFolderSummary, error) {
	f.readToken = token
	return f.listSkillFoldersResp, f.listSkillFoldersErr
}
func (f *fakeAPI) GetSiteChat(_ context.Context, token, siteID string) (apiclient.SiteChat, error) {
	f.readToken, f.getSiteChatSiteID = token, siteID
	return f.getSiteChatResp, f.getSiteChatErr
}

func (f *fakeAPI) ListSiteFiles(_ context.Context, token, siteID string) ([]apiclient.SiteFileMeta, error) {
	f.readToken, f.lastSiteID = token, siteID
	return f.listSiteFilesResp, f.listSiteFilesErr
}
func (f *fakeAPI) ReadSiteFile(_ context.Context, token, siteID, path string) (apiclient.FilePayload, error) {
	f.readToken, f.lastSiteID, f.lastReadPath = token, siteID, path
	return f.readSiteFileResp, f.readSiteFileErr
}
func (f *fakeAPI) DownloadSite(_ context.Context, token, siteID string) (apiclient.SiteDownload, error) {
	f.readToken, f.lastSiteID = token, siteID
	return f.downloadSiteResp, f.downloadSiteErr
}
func (f *fakeAPI) DownloadSkill(_ context.Context, token, skillID string) (apiclient.SkillDownload, error) {
	f.readToken, f.lastSkillID = token, skillID
	return f.downloadSkillResp, f.downloadSkillErr
}
func (f *fakeAPI) DownloadSkillFolder(_ context.Context, token, folderID string) (apiclient.SkillFolderDownload, error) {
	f.readToken, f.lastFolderID = token, folderID
	return f.downloadFolderResp, f.downloadFolderErr
}

func (f *fakeAPI) CreateSite(_ context.Context, token, slug, accessMode string) (apiclient.Site, error) {
	f.createToken, f.createSlug, f.createMode = token, slug, accessMode
	if f.createErr != nil {
		return apiclient.Site{}, f.createErr
	}
	return f.createResp, nil
}
func (f *fakeAPI) SetAccess(_ context.Context, token, siteID, mode, password string) error {
	f.setToken, f.setSiteID, f.setMode, f.setPassword = token, siteID, mode, password
	return f.setErr
}
func (f *fakeAPI) Deploy(_ context.Context, token, siteID string, files []apiclient.DeployFile, publish bool) (apiclient.DeployResult, error) {
	f.deployToken, f.deploySiteID, f.deployFiles, f.deployPublish = token, siteID, files, publish
	if f.deployErr != nil {
		return apiclient.DeployResult{}, f.deployErr
	}
	return f.deployResp, nil
}

// BuildJSX stands in for the API endpoint: it runs the real compiler and returns
// a component error as the endpoint's 400.
func (f *fakeAPI) BuildJSX(_ context.Context, _, _, filename, source string) ([]apiclient.DeployFile, error) {
	f.buildFilename = filename
	files, err := sitebuild.Build(filename, []byte(source))
	var buildErr *sitebuild.Error
	if errors.As(err, &buildErr) {
		return nil, &apiclient.Error{Status: http.StatusBadRequest, Message: buildErr.Error()}
	}
	if err != nil {
		return nil, err
	}
	out := make([]apiclient.DeployFile, 0, len(files))
	for _, bf := range files {
		out = append(out, apiclient.DeployFile{Path: bf.Path, Data: bf.Data, ContentType: bf.ContentType})
	}
	return out, nil
}
func (f *fakeAPI) CreateSkill(_ context.Context, token, slug, title string, folders []string) (apiclient.SkillInfo, error) {
	f.createSkillToken, f.createSkillSlug, f.createSkillTitle, f.createSkillFolders = token, slug, title, folders
	if f.createSkillErr != nil {
		return apiclient.SkillInfo{}, f.createSkillErr
	}
	return f.createSkillResp, nil
}
func (f *fakeAPI) UploadSkill(_ context.Context, token, skillID string, files []apiclient.FileUpload) (apiclient.UploadResult, error) {
	f.uploadToken, f.uploadSkillID, f.uploadFiles = token, skillID, files
	if f.uploadErr != nil {
		return apiclient.UploadResult{}, f.uploadErr
	}
	return f.uploadResp, nil
}
func (f *fakeAPI) SetSkillFolders(_ context.Context, token, skillID string, folderIDs []string) error {
	f.setFoldersToken, f.setFoldersSkillID, f.setFoldersIDs = token, skillID, folderIDs
	f.setFoldersCalls++
	return f.setFoldersErr
}
func (f *fakeAPI) CreateChatLog(_ context.Context, token, title, sourceTool, siteID string, imp apiclient.ChatImport) (apiclient.ChatCreateResult, error) {
	f.chatCreateToken, f.chatCreateTitle, f.chatCreateSource, f.chatCreateSiteID = token, title, sourceTool, siteID
	f.chatCreateImport = imp
	if f.chatCreateErr != nil {
		return apiclient.ChatCreateResult{}, f.chatCreateErr
	}
	return f.chatCreateResp, nil
}
func (f *fakeAPI) AppendChatMessages(_ context.Context, token, chatID string, imp apiclient.ChatImport) (apiclient.ChatAppendResult, error) {
	f.chatAppendToken, f.chatAppendID, f.chatAppendImport = token, chatID, imp
	if f.chatAppendErr != nil {
		return apiclient.ChatAppendResult{}, f.chatAppendErr
	}
	return f.chatAppendResp, nil
}
func (f *fakeAPI) AppendSiteChat(_ context.Context, token, siteID string, imp apiclient.ChatImport) (apiclient.ChatAppendResult, error) {
	f.siteChatToken, f.siteChatSiteID, f.siteChatImport = token, siteID, imp
	if f.siteChatErr != nil {
		return apiclient.ChatAppendResult{}, f.siteChatErr
	}
	return f.siteChatResp, nil
}
func (f *fakeAPI) SearchMemory(_ context.Context, token, query string, k int) ([]apiclient.Memory, error) {
	f.memSearchToken, f.memSearchQuery, f.memSearchK = token, query, k
	return f.memSearchResp, f.memSearchErr
}
func (f *fakeAPI) ListMemories(_ context.Context, token string, limit int) ([]apiclient.Memory, error) {
	f.memListToken, f.memListLimit = token, limit
	return f.memListResp, f.memListErr
}
func (f *fakeAPI) AddMemory(_ context.Context, token, content, kind, sourceTool string) (apiclient.Memory, bool, error) {
	f.memAddToken, f.memAddContent, f.memAddKind, f.memAddSource = token, content, kind, sourceTool
	if f.memAddErr != nil {
		return apiclient.Memory{}, false, f.memAddErr
	}
	return f.memAddResp, f.memAddCreated, nil
}

// --- list_sites -------------------------------------------------------------

func TestListSites(t *testing.T) {
	svc := &Service{API: &fakeAPI{listSitesResp: []apiclient.SiteSummary{
		{Slug: "docs", AccessMode: "public", CurrentVersionID: ptr("v1"), LiveURL: "https://acme--docs.dropwaycontent.com"},
		{Slug: "draft", AccessMode: "org_only"},
	}}}

	out, err := svc.ListSites(context.Background(), readTok)
	if err != nil {
		t.Fatalf("ListSites: %v", err)
	}
	if len(out.Sites) != 2 {
		t.Fatalf("want 2 sites, got %d", len(out.Sites))
	}
	if s := out.Sites[0]; s.Slug != "docs" || s.AccessMode != "public" || !s.Live || s.URL != "https://acme--docs.dropwaycontent.com" {
		t.Errorf("site[0] wrong: %+v", s)
	}
	if s := out.Sites[1]; !(s.Slug == "draft" && !s.Live && s.URL == "") {
		t.Errorf("non-live site should have Live=false and no URL: %+v", s)
	}
}

func TestListSites_StoreError(t *testing.T) {
	svc := &Service{API: &fakeAPI{listSitesErr: errors.New("boom")}}
	if _, err := svc.ListSites(context.Background(), readTok); err == nil {
		t.Fatal("expected store error to propagate")
	}
}

// --- list_files -------------------------------------------------------------

func TestListFiles_SortedPathsFromAPI(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs", CurrentVersionID: ptr("v1")}},
		listSiteFilesResp: []apiclient.SiteFileMeta{
			{Path: "logo.png"}, {Path: "index.html"}, {Path: "assets/app.js"},
		},
	}
	svc := &Service{API: api}
	out, err := svc.ListFiles(context.Background(), readTok, "docs")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	// The site is resolved to its id and the API is called with the forwarded token.
	if api.lastSiteID != "s1" || api.readToken != readTok {
		t.Errorf("API called with siteID=%q token=%q, want s1/%s", api.lastSiteID, api.readToken, readTok)
	}
	want := []string{"assets/app.js", "index.html", "logo.png"}
	if len(out.Files) != len(want) {
		t.Fatalf("want %v, got %v", want, out.Files)
	}
	for i := range want {
		if out.Files[i] != want[i] {
			t.Errorf("files[%d] = %q, want %q (sorted)", i, out.Files[i], want[i])
		}
	}
}

func TestListFiles_NotLiveIsEmpty(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s2", Slug: "draft", CurrentVersionID: nil}}}
	svc := &Service{API: api}
	out, err := svc.ListFiles(context.Background(), readTok, "draft")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(out.Files) != 0 {
		t.Errorf("a non-live site should list no files, got %v", out.Files)
	}
	// A non-live site short-circuits in the MCP; the file listing is never fetched.
	if api.lastSiteID != "" {
		t.Errorf("API should not be called for a non-live site (siteID=%q)", api.lastSiteID)
	}
}

func TestListFiles_UnknownSite(t *testing.T) {
	svc := &Service{API: &fakeAPI{}}
	if _, err := svc.ListFiles(context.Background(), readTok, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown site, got %v", err)
	}
}

// --- read_file --------------------------------------------------------------

func TestReadFile_Text(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs", CurrentVersionID: ptr("v1")}},
		readSiteFileResp: apiclient.FilePayload{
			Path: "index.html", Content: "<h1>hi</h1>", Encoding: "utf8", ContentType: "text/html",
		},
	}
	svc := &Service{API: api}
	out, err := svc.ReadFile(context.Background(), readTok, "docs", "index.html")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if out.Text != "<h1>hi</h1>" || out.ContentType != "text/html" || out.Base64 != "" {
		t.Errorf("text read wrong: %+v", out)
	}
	if api.lastSiteID != "s1" || api.lastReadPath != "index.html" {
		t.Errorf("API called with siteID=%q path=%q", api.lastSiteID, api.lastReadPath)
	}
}

func TestReadFile_BinaryIsBase64(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs", CurrentVersionID: ptr("v1")}},
		readSiteFileResp: apiclient.FilePayload{
			Path: "logo.png", Content: "//3/AAE=", Encoding: "base64", ContentType: "image/png",
		},
	}
	svc := &Service{API: api}
	out, err := svc.ReadFile(context.Background(), readTok, "docs", "logo.png")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if out.Base64 == "" || out.Text != "" {
		t.Errorf("binary file should be base64, not text: %+v", out)
	}
}

func TestReadFile_PathNotInManifest(t *testing.T) {
	// The API answers a missing path with 404; the tool maps it to ErrNotFound.
	api := &fakeAPI{
		listSitesResp:   []apiclient.SiteSummary{{ID: "s1", Slug: "docs", CurrentVersionID: ptr("v1")}},
		readSiteFileErr: &apiclient.Error{Status: 404, Message: "not found"},
	}
	svc := &Service{API: api}
	if _, err := svc.ReadFile(context.Background(), readTok, "docs", "secret.txt"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for missing path, got %v", err)
	}
}

func TestReadFile_NotLive(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s2", Slug: "draft", CurrentVersionID: nil}}}
	svc := &Service{API: api}
	if _, err := svc.ReadFile(context.Background(), readTok, "draft", "index.html"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for non-live site, got %v", err)
	}
}

// --- download_site ----------------------------------------------------------

func TestDownloadSite_AllFiles(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs", CurrentVersionID: ptr("v1")}},
		downloadSiteResp: apiclient.SiteDownload{
			Slug: "docs", SiteID: "s1", Files: []apiclient.FilePayload{
				{Path: "assets/app.js", Content: "console.log(1)", Encoding: "utf8", Size: 14},
				{Path: "index.html", Content: "<h1>hi</h1>", Encoding: "utf8", Size: 11},
				{Path: "logo.png", Content: "//3/AA==", Encoding: "base64", Size: 4},
			},
		},
	}
	svc := &Service{API: api}
	out, err := svc.DownloadSite(context.Background(), readTok, "docs")
	if err != nil {
		t.Fatalf("DownloadSite: %v", err)
	}
	if out.Truncated {
		t.Fatal("should not be truncated")
	}
	if len(out.Files) != 3 {
		t.Fatalf("want 3 files, got %d", len(out.Files))
	}
	// Order is whatever the API returned (the API sorts); the MCP preserves it.
	if out.Files[0].Path != "assets/app.js" || out.Files[1].Path != "index.html" || out.Files[2].Path != "logo.png" {
		t.Fatalf("files order not preserved: %+v", out.Files)
	}
	if out.Files[1].Text != "<h1>hi</h1>" || out.Files[1].Size != len("<h1>hi</h1>") {
		t.Errorf("index.html wrong: %+v", out.Files[1])
	}
	if out.Files[2].Base64 == "" || out.Files[2].Text != "" || out.Files[2].Size != 4 {
		t.Errorf("binary file should be base64 with raw size: %+v", out.Files[2])
	}
}

func TestDownloadSite_TruncatedPassthrough(t *testing.T) {
	// Truncation is decided by the API's byte budget; the MCP just relays the flag.
	api := &fakeAPI{
		listSitesResp:    []apiclient.SiteSummary{{ID: "s1", Slug: "docs", CurrentVersionID: ptr("v1")}},
		downloadSiteResp: apiclient.SiteDownload{Slug: "docs", SiteID: "s1", Truncated: true},
	}
	svc := &Service{API: api}
	out, err := svc.DownloadSite(context.Background(), readTok, "docs")
	if err != nil {
		t.Fatalf("DownloadSite: %v", err)
	}
	if !out.Truncated || len(out.Files) != 0 {
		t.Fatalf("expected the API's Truncated flag to pass through with no files: %+v", out)
	}
}

func TestDownloadSite_NotLive(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s2", Slug: "draft", CurrentVersionID: nil}}}
	svc := &Service{API: api}
	out, err := svc.DownloadSite(context.Background(), readTok, "draft")
	if err != nil {
		t.Fatalf("DownloadSite: %v", err)
	}
	if len(out.Files) != 0 || out.Truncated {
		t.Errorf("non-live site should download nothing: %+v", out)
	}
	if api.lastSiteID != "" {
		t.Errorf("API should not be called for a non-live site")
	}
}

// --- create_site ------------------------------------------------------------

func TestCreateSite_ForwardsAndMaps(t *testing.T) {
	api := &fakeAPI{createResp: apiclient.Site{Slug: "blog", AccessMode: "org_only", URL: "https://acme--blog.dropwaycontent.com"}}
	svc := &Service{API: api}
	out, err := svc.CreateSite(context.Background(), "tok-123", "blog", "org_only")
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if api.createToken != "tok-123" || api.createSlug != "blog" || api.createMode != "org_only" {
		t.Errorf("API not called with the right args: %+v", api)
	}
	if out.Slug != "blog" || out.AccessMode != "org_only" || out.URL == "" {
		t.Errorf("result not mapped from the API response: %+v", out)
	}
}

func TestCreateSite_APIErrorPropagates(t *testing.T) {
	api := &fakeAPI{createErr: &apiclient.Error{Status: 402, Message: "site limit reached"}}
	svc := &Service{API: api}
	_, err := svc.CreateSite(context.Background(), "tok", "blog", "")
	if err == nil {
		t.Fatal("expected the API error to propagate")
	}
}

// A loose agent-supplied slug is normalized to the canonical grammar BEFORE the
// API call (mirroring the dashboard/CLI), so it never 400s on shape (H1).
func TestCreateSite_NormalizesSlug(t *testing.T) {
	api := &fakeAPI{createResp: apiclient.Site{Slug: "my-blog", AccessMode: "org_only"}}
	svc := &Service{API: api}
	if _, err := svc.CreateSite(context.Background(), "tok", "My Blog!", "org_only"); err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if api.createSlug != "my-blog" {
		t.Errorf("API called with slug %q, want %q (normalized)", api.createSlug, "my-blog")
	}
}

// A slug with no usable characters errors locally without an API call.
func TestCreateSite_RejectsUnusableSlug(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	if _, err := svc.CreateSite(context.Background(), "tok", "!!!", ""); err == nil {
		t.Fatal("expected an error for a slug with no usable characters")
	}
	if api.createSlug != "" {
		t.Errorf("API should not have been called; got slug %q", api.createSlug)
	}
}

// --- set_site_access --------------------------------------------------------

func TestSetAccess_ResolvesSlugToID(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "site-xyz", Slug: "docs"}}}
	svc := &Service{API: api}
	out, err := svc.SetAccess(context.Background(), "tok-7", "docs", "public", "")
	if err != nil {
		t.Fatalf("SetAccess: %v", err)
	}
	if api.setSiteID != "site-xyz" {
		t.Errorf("slug not resolved to id: setSiteID=%q, want site-xyz", api.setSiteID)
	}
	if api.setToken != "tok-7" || api.setMode != "public" {
		t.Errorf("API not called with the right args: %+v", api)
	}
	if out.Slug != "docs" || out.Mode != "public" {
		t.Errorf("result wrong: %+v", out)
	}
}

func TestSetAccess_UnknownSiteDoesNotCallAPI(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	if _, err := svc.SetAccess(context.Background(), "tok", "ghost", "public", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown site, got %v", err)
	}
	if api.setSiteID != "" {
		t.Error("API must not be called when the slug doesn't resolve")
	}
}

func TestSetAccess_PasswordForwarded(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs"}}}
	svc := &Service{API: api}
	if _, err := svc.SetAccess(context.Background(), "tok", "docs", "password", "hunter2"); err != nil {
		t.Fatalf("SetAccess: %v", err)
	}
	if api.setMode != "password" || api.setPassword != "hunter2" {
		t.Errorf("password mode not forwarded: %+v", api)
	}
}

// --- deploy_site ------------------------------------------------------------

func TestDeploySite_DecodesAndForwards(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "site-1", Slug: "docs"}},
		deployResp: apiclient.DeployResult{
			VersionID: "v1", LiveURL: "https://acme--docs.dropwaycontent.com", FilesUploaded: 2, Published: true,
		},
	}
	svc := &Service{API: api}
	files := []deployFileIn{
		{Path: "index.html", Text: "<h1>hi</h1>"},
		{Path: "logo.png", Base64: "AAEC"}, // 3 bytes: 0x00 0x01 0x02
	}
	out, err := svc.DeploySite(context.Background(), "tok-9", "docs", files, true)
	if err != nil {
		t.Fatalf("DeploySite: %v", err)
	}
	// Slug resolved to id, token + publish forwarded.
	if api.deploySiteID != "site-1" || api.deployToken != "tok-9" || !api.deployPublish {
		t.Errorf("forwarded args wrong: %+v", api)
	}
	// Files decoded: text → raw bytes, base64 → decoded bytes.
	if len(api.deployFiles) != 2 {
		t.Fatalf("want 2 files, got %d", len(api.deployFiles))
	}
	if string(api.deployFiles[0].Data) != "<h1>hi</h1>" {
		t.Errorf("text file not decoded: %q", api.deployFiles[0].Data)
	}
	if want := []byte{0x00, 0x01, 0x02}; !bytes.Equal(api.deployFiles[1].Data, want) {
		t.Errorf("base64 file decoded wrong: %v, want %v", api.deployFiles[1].Data, want)
	}
	// Result mapped from the API.
	if out.VersionID != "v1" || out.LiveURL == "" || out.FilesUploaded != 2 || !out.Published {
		t.Errorf("result not mapped: %+v", out)
	}
}

func TestDeploySite_CompilesASingleComponent(t *testing.T) {
	t.Cleanup(sitebuild.Cleanup)
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "site-1", Slug: "docs"}},
		deployResp:    apiclient.DeployResult{VersionID: "v1", Published: true},
	}
	svc := &Service{API: api}
	src := "import { useState } from \"react\";\nexport default function App() { const [n] = useState(2); return <b>{n}</b>; }\n"
	out, err := svc.DeploySite(context.Background(), "tok", "docs", []deployFileIn{{Path: "src/App.jsx", Text: src}}, true)
	if err != nil {
		t.Fatalf("DeploySite: %v", err)
	}
	paths := map[string]string{}
	for _, f := range api.deployFiles {
		paths[f.Path] = f.ContentType
	}
	if len(paths) != 4 || paths["index.html"] != "text/html; charset=utf-8" || paths["App.jsx"] == "" {
		t.Errorf("deployed files = %v", paths)
	}
	if out.Built != "App.jsx" || api.buildFilename != "src/App.jsx" {
		t.Errorf("Built = %q (sent %q), want App.jsx", out.Built, api.buildFilename)
	}
}

func TestDeploySite_ComponentBuildErrorIsReturned(t *testing.T) {
	t.Cleanup(sitebuild.Cleanup)
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "site-1", Slug: "docs"}}}
	svc := &Service{API: api}
	_, err := svc.DeploySite(context.Background(), "tok", "docs",
		[]deployFileIn{{Path: "App.tsx", Text: "export const x: number = 1;\n"}}, true)
	if err == nil || !strings.Contains(err.Error(), "no default export") {
		t.Fatalf("err = %v, want a no-default-export build error", err)
	}
	if api.deployFiles != nil {
		t.Error("nothing should be deployed when the build fails")
	}
}

func TestDeploySite_StageWithoutPublish(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs"}},
		deployResp:    apiclient.DeployResult{VersionID: "v2", Published: false},
	}
	svc := &Service{API: api}
	out, err := svc.DeploySite(context.Background(), "tok", "docs", []deployFileIn{{Path: "index.html", Text: "x"}}, false)
	if err != nil {
		t.Fatalf("DeploySite: %v", err)
	}
	if api.deployPublish {
		t.Error("publish=false should be forwarded")
	}
	if out.Published || out.LiveURL != "" {
		t.Errorf("staged deploy should not be published: %+v", out)
	}
}

func TestDeploySite_InvalidBase64(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs"}}}
	svc := &Service{API: api}
	_, err := svc.DeploySite(context.Background(), "tok", "docs", []deployFileIn{{Path: "x", Base64: "!!!notb64"}}, true)
	if err == nil {
		t.Fatal("expected an invalid-base64 error")
	}
	if api.deploySiteID != "" {
		t.Error("API must not be called when a file fails to decode")
	}
}

func TestDeploySite_NoFiles(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs"}}}
	svc := &Service{API: api}
	if _, err := svc.DeploySite(context.Background(), "tok", "docs", nil, true); err == nil {
		t.Fatal("expected an error for an empty file set")
	}
}

// The deploy_site input schema must publish `files` as a plain "array" and
// `publish` as a plain "boolean" — NOT "[null, …]" unions, which some MCP clients
// coerce to strings (the array/bool then fails validation). Regression guard.
func TestDeploySite_SchemaHasPlainTypes(t *testing.T) {
	s := inputSchema[deploySiteIn]()
	files := s.Properties["files"]
	if files == nil || files.Type != "array" || len(files.Types) != 0 {
		t.Fatalf("files type = %q / %v, want plain \"array\"", files.Type, files.Types)
	}
	if files.Items == nil || files.Items.Type != "object" {
		t.Fatalf("files.items should be an object schema, got %+v", files.Items)
	}
	pub := s.Properties["publish"]
	if pub == nil || pub.Type != "boolean" || len(pub.Types) != 0 {
		t.Fatalf("publish type = %q / %v, want plain \"boolean\"", pub.Type, pub.Types)
	}
	if s.Type != "object" {
		t.Fatalf("top-level type = %q, want object", s.Type)
	}
}

func TestDeploySite_UnknownSite(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	if _, err := svc.DeploySite(context.Background(), "tok", "ghost", []deployFileIn{{Path: "i", Text: "x"}}, true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if api.deploySiteID != "" {
		t.Error("API must not be called for an unknown site")
	}
}

// --- list_skills --------------------------------------------------------------

func TestListSkills_MapsFieldsAndOwner(t *testing.T) {
	api := &fakeAPI{listSkillsResp: []apiclient.SkillSummary{
		{
			ID: "sk1", Slug: "writing", Title: "Writing", Description: "House style",
			OwnerID: "user-9", CurrentVersionID: ptr("v1"), SizeBytes: 1234,
			Folders: []apiclient.SkillFolderRef{{Slug: "product", Title: "Product", IsPreset: true}},
		},
		{ID: "sk2", Slug: "seeded", IsSeeded: true, CurrentVersionID: ptr("v2")},
	}}
	svc := &Service{API: api}

	out, err := svc.ListSkills(context.Background(), readTok, "", "", false)
	if err != nil {
		t.Fatalf("ListSkills: %v", err)
	}
	if len(out.Skills) != 2 {
		t.Fatalf("want 2 skills, got %d", len(out.Skills))
	}
	s := out.Skills[0]
	if s.Name != "writing" || s.Title != "Writing" || s.Description != "House style" || s.SizeBytes != 1234 || s.Owner != "user-9" {
		t.Errorf("skill[0] wrong: %+v", s)
	}
	if len(s.Folders) != 1 || s.Folders[0].Slug != "product" || !s.Folders[0].IsPreset {
		t.Errorf("skill[0] folders wrong: %+v", s.Folders)
	}
	if out.Skills[1].Owner != "Dropway" {
		t.Errorf("seed-owned skill should render owner 'Dropway', got %q", out.Skills[1].Owner)
	}
}

func TestListSkills_ForwardsFilters(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	if _, err := svc.ListSkills(context.Background(), readTok, "style", "product", true); err != nil {
		t.Fatalf("ListSkills: %v", err)
	}
	if api.listSkillsQuery != "style" || api.listSkillsFolder != "product" || !api.listSkillsPresets {
		t.Errorf("filters not forwarded to the API: query=%q folder=%q presets=%v",
			api.listSkillsQuery, api.listSkillsFolder, api.listSkillsPresets)
	}
}

func TestListSkills_ExposesVersion(t *testing.T) {
	api := &fakeAPI{listSkillsResp: []apiclient.SkillSummary{
		{ID: "sk1", Slug: "writing", CurrentVersionID: ptr("v3"), Version: 3},
	}}
	svc := &Service{API: api}
	out, err := svc.ListSkills(context.Background(), readTok, "", "", false)
	if err != nil {
		t.Fatalf("ListSkills: %v", err)
	}
	if out.Skills[0].Version != 3 {
		t.Errorf("want version 3, got %d", out.Skills[0].Version)
	}
}

func TestCheckSkillUpdates(t *testing.T) {
	api := &fakeAPI{listSkillsResp: []apiclient.SkillSummary{
		{Slug: "writing", Version: 3},
		{Slug: "review", Version: 1},
	}}
	svc := &Service{API: api}
	out, err := svc.CheckSkillUpdates(context.Background(), readTok, checkSkillUpdatesIn{Installed: []installedSkill{
		{Name: "writing", Version: 1}, // behind (3 > 1) → outdated
		{Name: "review", Version: 1},  // up to date
		{Name: "gone", Version: 2},    // no longer in the org → latest 0, not outdated
	}})
	if err != nil {
		t.Fatalf("CheckSkillUpdates: %v", err)
	}
	byName := map[string]skillUpdateInfo{}
	for _, u := range out.Updates {
		byName[u.Name] = u
	}
	if u := byName["writing"]; !u.Outdated || u.LatestVersion != 3 || u.InstalledVersion != 1 {
		t.Errorf("writing update wrong: %+v", u)
	}
	if u := byName["review"]; u.Outdated || u.LatestVersion != 1 {
		t.Errorf("review should be up to date: %+v", u)
	}
	if u := byName["gone"]; u.Outdated || u.LatestVersion != 0 {
		t.Errorf("removed skill should not be outdated: %+v", u)
	}
}

// --- download_skill -----------------------------------------------------------

func TestDownloadSkill_TextAndBinaryEncoding(t *testing.T) {
	// The skill is resolved to its id via the API listing; the bytes come from the API.
	api := &fakeAPI{
		listSkillsResp: []apiclient.SkillSummary{{ID: "sk1", Slug: "writing", CurrentVersionID: ptr("v1"), Version: 2}},
		downloadSkillResp: apiclient.SkillDownload{
			Slug: "writing", SkillID: "sk1", Version: 2, Files: []apiclient.FilePayload{
				{Path: "SKILL.md", Content: "# a skill\n", Encoding: "utf8"},
				{Path: "assets/logo.png", Content: "//3/AA==", Encoding: "base64"},
			},
		},
	}
	svc := &Service{API: api}

	out, err := svc.DownloadSkill(context.Background(), readTok, "writing")
	if err != nil {
		t.Fatalf("DownloadSkill: %v", err)
	}
	if api.lastSkillID != "sk1" || api.readToken != readTok {
		t.Errorf("API called with skillID=%q token=%q", api.lastSkillID, api.readToken)
	}
	if out.Name != "writing" || out.Truncated {
		t.Fatalf("out wrong: %+v", out)
	}
	// The download carries the current version so a client can record it and later
	// detect updates (via check_skill_updates).
	if out.Version != 2 {
		t.Errorf("download should carry version 2, got %d", out.Version)
	}
	if len(out.Files) != 2 {
		t.Fatalf("want 2 files, got %d", len(out.Files))
	}
	if out.Files[0].Path != "SKILL.md" || out.Files[0].Encoding != "utf8" || out.Files[0].Content != "# a skill\n" {
		t.Errorf("SKILL.md wrong: %+v", out.Files[0])
	}
	if out.Files[1].Path != "assets/logo.png" || out.Files[1].Encoding != "base64" || out.Files[1].Content == "" {
		t.Errorf("binary file should be base64: %+v", out.Files[1])
	}
}

func TestDownloadSkill_UnknownSkill(t *testing.T) {
	svc := &Service{API: &fakeAPI{}}
	if _, err := svc.DownloadSkill(context.Background(), readTok, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown skill, got %v", err)
	}
}

func TestDownloadSkill_NoContentErrors(t *testing.T) {
	api := &fakeAPI{listSkillsResp: []apiclient.SkillSummary{{ID: "sk9", Slug: "empty", CurrentVersionID: nil}}}
	svc := &Service{API: api}
	if _, err := svc.DownloadSkill(context.Background(), readTok, "empty"); err == nil {
		t.Fatal("expected an error for a skill with no finalized upload")
	}
	// The no-content case short-circuits in the MCP; the download is never fetched.
	if api.lastSkillID != "" {
		t.Errorf("API should not be called for a skill with no content")
	}
}

func TestDownloadSkill_TruncatedPassthrough(t *testing.T) {
	// The API applies the byte budget; the MCP relays its Truncated flag.
	api := &fakeAPI{
		listSkillsResp:    []apiclient.SkillSummary{{ID: "sk1", Slug: "writing", CurrentVersionID: ptr("v1")}},
		downloadSkillResp: apiclient.SkillDownload{Slug: "writing", SkillID: "sk1", Truncated: true},
	}
	svc := &Service{API: api}
	out, err := svc.DownloadSkill(context.Background(), readTok, "writing")
	if err != nil {
		t.Fatalf("DownloadSkill: %v", err)
	}
	if !out.Truncated || len(out.Files) != 0 {
		t.Errorf("an over-cap skill should be truncated with no files: %+v", out)
	}
}

// --- download_skill_folder ------------------------------------------------------

func TestDownloadSkillFolder_SharedCapTruncation(t *testing.T) {
	// The API decides the shared budget and marks each skill; the MCP reshapes the
	// per-skill entries and synthesizes the note from the truncated set.
	api := &fakeAPI{
		listSkillFoldersResp: []apiclient.SkillFolderSummary{{ID: "f1", Slug: "product", Title: "Product", ItemCount: 2}},
		downloadFolderResp: apiclient.SkillFolderDownload{
			Skills: []apiclient.SkillDownload{
				{Slug: "a", SkillID: "sk1", Files: []apiclient.FilePayload{
					{Path: "SKILL.md", Content: "# a\n", Encoding: "utf8"},
					{Path: "assets/logo.png", Content: "//3/AA==", Encoding: "base64"},
				}},
				{Slug: "b", SkillID: "sk2", Truncated: true},
			},
			Warnings: []string{"some skills were not inlined"},
		},
	}
	svc := &Service{API: api}

	out, err := svc.DownloadSkillFolder(context.Background(), readTok, "product")
	if err != nil {
		t.Fatalf("DownloadSkillFolder: %v", err)
	}
	if api.lastFolderID != "f1" || api.readToken != readTok {
		t.Errorf("API called with folderID=%q token=%q", api.lastFolderID, api.readToken)
	}
	if out.Folder != "product" || len(out.Skills) != 2 {
		t.Fatalf("out wrong: %+v", out)
	}
	if out.Skills[0].Name != "a" || out.Skills[0].Truncated || len(out.Skills[0].Files) != 2 {
		t.Errorf("skill a should be fully included: %+v", out.Skills[0])
	}
	if out.Skills[1].Name != "b" || !out.Skills[1].Truncated || len(out.Skills[1].Files) != 0 {
		t.Errorf("skill b should be truncated with no files: %+v", out.Skills[1])
	}
	if out.Note == "" {
		t.Error("a truncated folder download should carry a note pointing at download_skill")
	}
}

func TestDownloadSkillFolder_UnknownFolder(t *testing.T) {
	svc := &Service{API: &fakeAPI{}}
	if _, err := svc.DownloadSkillFolder(context.Background(), readTok, "ghost"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown folder, got %v", err)
	}
}

// --- upload_skill ---------------------------------------------------------------

func TestUploadSkill_CreatesWhenAbsent(t *testing.T) {
	api := &fakeAPI{
		// absent from listSkillsResp → create; folders resolved post-create.
		createSkillResp:      apiclient.SkillInfo{ID: "sk-new", Slug: "writing"},
		uploadResp:           apiclient.UploadResult{VersionID: "v1", VersionNo: 1, Warnings: []string{"w"}},
		listSkillFoldersResp: []apiclient.SkillFolderSummary{{ID: "f1", Slug: "product", Title: "Product"}},
	}
	svc := &Service{API: api}

	in := uploadSkillIn{
		Name:    "writing",
		Title:   "Writing",
		Folders: []string{"product"},
		Files: []uploadSkillFileIn{
			{Path: "SKILL.md", Content: "# hi"},
			{Path: "assets/logo.png", Content: "AAEC", Encoding: "base64"}, // 0x00 0x01 0x02
		},
	}
	out, err := svc.UploadSkill(context.Background(), "tok-5", in)
	if err != nil {
		t.Fatalf("UploadSkill: %v", err)
	}
	// Create forwarded the token, slug, and title — but NO folders (the create is
	// what triggers seeding; folders are applied afterwards via SetSkillFolders).
	if api.createSkillToken != "tok-5" || api.createSkillSlug != "writing" || api.createSkillTitle != "Writing" {
		t.Errorf("create args wrong: %+v", api)
	}
	if len(api.createSkillFolders) != 0 {
		t.Errorf("create should be called with no folders, got: %v", api.createSkillFolders)
	}
	// Upload ran against the created skill under the same token.
	if api.uploadToken != "tok-5" || api.uploadSkillID != "sk-new" {
		t.Errorf("upload args wrong: token=%q skill=%q", api.uploadToken, api.uploadSkillID)
	}
	// Folders were resolved (post-seed) and applied to the created skill.
	if api.setFoldersToken != "tok-5" || api.setFoldersSkillID != "sk-new" {
		t.Errorf("SetSkillFolders args wrong: token=%q skill=%q", api.setFoldersToken, api.setFoldersSkillID)
	}
	if len(api.setFoldersIDs) != 1 || api.setFoldersIDs[0] != "f1" {
		t.Errorf("folder slug not resolved to id: %v", api.setFoldersIDs)
	}
	// Files decoded: text → raw bytes, base64 → decoded bytes.
	if len(api.uploadFiles) != 2 || string(api.uploadFiles[0].Content) != "# hi" {
		t.Fatalf("upload files wrong: %+v", api.uploadFiles)
	}
	if want := []byte{0x00, 0x01, 0x02}; !bytes.Equal(api.uploadFiles[1].Content, want) {
		t.Errorf("base64 file decoded wrong: %v, want %v", api.uploadFiles[1].Content, want)
	}
	if out.Name != "writing" || out.SkillID != "sk-new" || out.VersionNo != 1 || len(out.Warnings) != 1 {
		t.Errorf("result wrong: %+v", out)
	}
}

func TestUploadSkill_ReusesExistingSkill(t *testing.T) {
	api := &fakeAPI{
		uploadResp:     apiclient.UploadResult{VersionID: "v2", VersionNo: 2},
		listSkillsResp: []apiclient.SkillSummary{{ID: "sk-old", Slug: "writing", CurrentVersionID: ptr("v1")}},
	}
	svc := &Service{API: api}

	out, err := svc.UploadSkill(context.Background(), "tok", uploadSkillIn{
		Name:  "writing",
		Files: []uploadSkillFileIn{{Path: "SKILL.md", Content: "# v2"}},
	})
	if err != nil {
		t.Fatalf("UploadSkill: %v", err)
	}
	if api.createSkillSlug != "" {
		t.Error("create must not be called when the skill already exists")
	}
	if api.uploadSkillID != "sk-old" {
		t.Errorf("upload should target the existing skill: %q", api.uploadSkillID)
	}
	if api.setFoldersCalls != 0 {
		t.Error("a re-upload (reuse) must not re-file the skill's folders")
	}
	if out.SkillID != "sk-old" || out.VersionNo != 2 {
		t.Errorf("result wrong: %+v", out)
	}
}

func TestUploadSkill_RequiresRootSkillMD(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	_, err := svc.UploadSkill(context.Background(), "tok", uploadSkillIn{
		Name:  "writing",
		Files: []uploadSkillFileIn{{Path: "notes.md", Content: "x"}},
	})
	if err == nil {
		t.Fatal("expected an error without a root SKILL.md")
	}
	if api.createSkillSlug != "" || api.uploadSkillID != "" {
		t.Error("API must not be called when SKILL.md is missing")
	}
}

// An unknown folder slug is now caught AFTER the create+upload (the create is what
// seeds the org's folders, so resolution must run post-seed). The error still lists
// the available slugs — which are non-empty precisely because seeding has run — and
// SetSkillFolders is never called for the bad slug.
func TestUploadSkill_UnknownFolderListsAvailable(t *testing.T) {
	api := &fakeAPI{
		createSkillResp:      apiclient.SkillInfo{ID: "sk-new", Slug: "writing"},
		listSkillFoldersResp: []apiclient.SkillFolderSummary{{ID: "f1", Slug: "product"}},
	}
	svc := &Service{API: api}
	_, err := svc.UploadSkill(context.Background(), "tok", uploadSkillIn{
		Name:    "writing",
		Folders: []string{"ghost"},
		Files:   []uploadSkillFileIn{{Path: "SKILL.md", Content: "x"}},
	})
	if err == nil || !strings.Contains(err.Error(), "product") {
		t.Fatalf("want an unknown-folder error listing available folders, got %v", err)
	}
	if api.setFoldersCalls != 0 {
		t.Error("SetSkillFolders must not be called for an unknown folder slug")
	}
}

func TestUploadSkill_UnsafePathRejected(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	_, err := svc.UploadSkill(context.Background(), "tok", uploadSkillIn{
		Name:  "writing",
		Files: []uploadSkillFileIn{{Path: "SKILL.md", Content: "x"}, {Path: "../escape.md", Content: "x"}},
	})
	if err == nil {
		t.Fatal("expected an error for a path containing '..'")
	}
	if api.uploadSkillID != "" {
		t.Error("API must not be called for an unsafe path")
	}
}

// --- share_chat -----------------------------------------------------------------

func TestShareChat_ResolvesSiteAndMaps(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{
			{ID: "site-1", Slug: "docs", CurrentVersionID: ptr("v1"), LiveURL: "https://acme--docs.dropwaycontent.com"},
		},
		chatCreateResp: apiclient.ChatCreateResult{
			ChatLog:  apiclient.ChatLogInfo{ID: "chat-1", Title: "Build log"},
			Appended: 3, Pruned: 1, Window: 50, Dropped: 2,
		},
	}
	svc := &Service{API: api}
	in := shareChatIn{
		Site:       "docs",
		Title:      "Build log",
		SourceTool: "claude_code",
		Transcript: "User: hi\nAssistant: hello",
		Format:     "text",
		Messages: []chatMessageIn{
			{Content: "done", Role: "assistant"},
			{Kind: "action", Content: "wired the nav", Meta: &chatActionMeta{Action: "file_edit", Paths: []string{"index.html"}}},
		},
	}
	out, err := svc.ShareChat(context.Background(), "tok-3", in)
	if err != nil {
		t.Fatalf("ShareChat: %v", err)
	}
	// Slug resolved to id; token + metadata forwarded.
	if api.chatCreateToken != "tok-3" || api.chatCreateSiteID != "site-1" ||
		api.chatCreateTitle != "Build log" || api.chatCreateSource != "claude_code" {
		t.Errorf("create args wrong: %+v", api)
	}
	// Import payload carried through, incl. the action meta conversion.
	if api.chatCreateImport.Transcript == "" || api.chatCreateImport.Format != "text" {
		t.Errorf("transcript not forwarded: %+v", api.chatCreateImport)
	}
	if len(api.chatCreateImport.Messages) != 2 {
		t.Fatalf("want 2 messages, got %d", len(api.chatCreateImport.Messages))
	}
	if m := api.chatCreateImport.Messages[1]; m.Kind != "action" || m.Meta == nil ||
		m.Meta.Action != "file_edit" || len(m.Meta.Paths) != 1 || m.Meta.Paths[0] != "index.html" {
		t.Errorf("action meta not converted: %+v", m)
	}
	// Result mapped, with a viewer hint pointing at the site.
	if out.ChatID != "chat-1" || out.Site != "docs" || out.Appended != 3 || out.Pruned != 1 || out.Window != 50 || out.Dropped != 2 {
		t.Errorf("result not mapped: %+v", out)
	}
	if !strings.Contains(out.ViewerHint, "How this was made") || !strings.Contains(out.ViewerHint, "acme--docs.dropwaycontent.com") {
		t.Errorf("viewer hint should name the panel and the site URL: %q", out.ViewerHint)
	}
}

func TestShareChat_UnattachedSkipsSiteLookup(t *testing.T) {
	api := &fakeAPI{chatCreateResp: apiclient.ChatCreateResult{ChatLog: apiclient.ChatLogInfo{ID: "chat-2"}}}
	svc := &Service{API: api}
	out, err := svc.ShareChat(context.Background(), "tok", shareChatIn{Transcript: "hi"})
	if err != nil {
		t.Fatalf("ShareChat: %v", err)
	}
	if api.chatCreateSiteID != "" {
		t.Errorf("unattached share must pass no site_id, got %q", api.chatCreateSiteID)
	}
	if out.ChatID != "chat-2" || out.Site != "" {
		t.Errorf("result wrong: %+v", out)
	}
	if !strings.Contains(out.ViewerHint, "attach") {
		t.Errorf("unattached hint should point at attaching: %q", out.ViewerHint)
	}
}

func TestShareChat_UnknownSiteDoesNotCallAPI(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	if _, err := svc.ShareChat(context.Background(), "tok", shareChatIn{Site: "ghost"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown site, got %v", err)
	}
	if api.chatCreateToken != "" {
		t.Error("API must not be called when the slug doesn't resolve")
	}
}

func TestShareChat_APIErrorPropagates(t *testing.T) {
	api := &fakeAPI{chatCreateErr: &apiclient.Error{Status: 402, Message: "chat log limit reached"}}
	svc := &Service{API: api}
	if _, err := svc.ShareChat(context.Background(), "tok", shareChatIn{Transcript: "hi"}); err == nil {
		t.Fatal("expected the API error to propagate")
	}
}

// share_chat's input schema must publish `messages` (and the nested `paths`) as
// plain arrays (see the deploy_site regression guard).
func TestShareChat_SchemaHasPlainTypes(t *testing.T) {
	s := inputSchema[shareChatIn]()
	msgs := s.Properties["messages"]
	if msgs == nil || msgs.Type != "array" || len(msgs.Types) != 0 {
		t.Fatalf("messages type = %q / %v, want plain \"array\"", msgs.Type, msgs.Types)
	}
	if msgs.Items == nil || msgs.Items.Type != "object" {
		t.Fatalf("messages.items should be an object schema, got %+v", msgs.Items)
	}
}

// --- append_chat ------------------------------------------------------------------

func TestAppendChat_BySiteResolvesSlug(t *testing.T) {
	api := &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "site-1", Slug: "docs"}},
		siteChatResp:  apiclient.ChatAppendResult{Appended: 2, Pruned: 1, Window: 50},
	}
	svc := &Service{API: api}
	in := appendChatIn{
		Site: "docs",
		Messages: []chatMessageIn{
			{Content: "adding a pricing section", Role: "assistant"},
			{Kind: "action", Content: "kept the hero copy short on purpose", Meta: &chatActionMeta{Action: "tool_use", Tool: "deploy_site"}},
		},
	}
	out, err := svc.AppendChat(context.Background(), "tok-4", in)
	if err != nil {
		t.Fatalf("AppendChat: %v", err)
	}
	if api.siteChatToken != "tok-4" || api.siteChatSiteID != "site-1" {
		t.Errorf("site append args wrong: %+v", api)
	}
	if api.chatAppendID != "" {
		t.Error("the chat_id endpoint must not be called for a site append")
	}
	if m := api.siteChatImport.Messages[1]; m.Meta == nil || m.Meta.Action != "tool_use" || m.Meta.Tool != "deploy_site" {
		t.Errorf("action meta not converted: %+v", m)
	}
	if out.Site != "docs" || out.ChatID != "" || out.Appended != 2 || out.Pruned != 1 || out.Window != 50 {
		t.Errorf("result wrong: %+v", out)
	}
}

func TestAppendChat_ByChatID(t *testing.T) {
	api := &fakeAPI{chatAppendResp: apiclient.ChatAppendResult{Appended: 1}}
	svc := &Service{API: api}
	out, err := svc.AppendChat(context.Background(), "tok", appendChatIn{
		ChatID:   "chat-7",
		Messages: []chatMessageIn{{Content: "hi", Role: "user"}},
	})
	if err != nil {
		t.Fatalf("AppendChat: %v", err)
	}
	if api.chatAppendID != "chat-7" || api.chatAppendToken != "tok" {
		t.Errorf("chat append args wrong: %+v", api)
	}
	if api.siteChatSiteID != "" {
		t.Error("the site endpoint must not be called for a chat_id append")
	}
	if out.ChatID != "chat-7" || out.Appended != 1 {
		t.Errorf("result wrong: %+v", out)
	}
}

func TestAppendChat_ExactlyOneTarget(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs"}}}
	svc := &Service{API: api}
	msgs := []chatMessageIn{{Content: "x", Role: "user"}}
	if _, err := svc.AppendChat(context.Background(), "tok", appendChatIn{Messages: msgs}); err == nil {
		t.Fatal("expected an error when neither site nor chat_id is set")
	}
	if _, err := svc.AppendChat(context.Background(), "tok", appendChatIn{Site: "docs", ChatID: "c1", Messages: msgs}); err == nil {
		t.Fatal("expected an error when both site and chat_id are set")
	}
	if api.chatAppendID != "" || api.siteChatSiteID != "" {
		t.Error("API must not be called for an ambiguous target")
	}
}

func TestAppendChat_RequiresPayload(t *testing.T) {
	api := &fakeAPI{listSitesResp: []apiclient.SiteSummary{{ID: "s1", Slug: "docs"}}}
	svc := &Service{API: api}
	if _, err := svc.AppendChat(context.Background(), "tok", appendChatIn{Site: "docs"}); err == nil {
		t.Fatal("expected an error for an append with no messages and no transcript")
	}
	if api.siteChatSiteID != "" {
		t.Error("API must not be called for an empty payload")
	}
}

func TestAppendChat_UnknownSiteDoesNotCallAPI(t *testing.T) {
	api := &fakeAPI{}
	svc := &Service{API: api}
	_, err := svc.AppendChat(context.Background(), "tok", appendChatIn{
		Site: "ghost", Messages: []chatMessageIn{{Content: "x", Role: "user"}},
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown site, got %v", err)
	}
	if api.siteChatSiteID != "" {
		t.Error("API must not be called when the slug doesn't resolve")
	}
}

// --- get_site_chat ----------------------------------------------------------------

// siteChatFixture returns a fakeAPI wired so "docs" resolves to site-1 and the
// API serves that site's attached chat log + messages.
func siteChatFixture() *fakeAPI {
	return &fakeAPI{
		listSitesResp: []apiclient.SiteSummary{{ID: "site-1", Slug: "docs"}},
		getSiteChatResp: apiclient.SiteChat{
			ChatLog: apiclient.ChatLogInfo{
				ID: "chat-1", SiteID: ptr("site-1"), Title: "Build log", SourceTool: "claude_code",
				PanelEnabled: true, MessageCount: 3,
				CreatedAt: time.Date(2026, 7, 14, 10, 0, 0, 0, time.UTC),
			},
			Messages: []apiclient.ChatMessageDTO{
				{Seq: 1, Role: "user", Kind: "chat", Content: "build me a docs site",
					CreatedAt: time.Date(2026, 7, 14, 10, 1, 0, 0, time.UTC)},
				{Seq: 2, Role: "assistant", Kind: "action", Content: "scaffolded the layout",
					Meta:      []byte(`{"action":"file_edit","paths":["index.html","style.css"]}`),
					CreatedAt: time.Date(2026, 7, 14, 10, 2, 0, 0, time.UTC)},
				{Seq: 3, Role: "assistant", Kind: "chat", Content: "done!",
					CreatedAt: time.Date(2026, 7, 14, 10, 3, 0, 0, time.UTC)},
			},
		},
	}
}

func TestGetSiteChat_MapsLogAndMessages(t *testing.T) {
	api := siteChatFixture()
	svc := &Service{API: api}

	out, err := svc.GetSiteChat(context.Background(), readTok, "docs")
	if err != nil {
		t.Fatalf("GetSiteChat: %v", err)
	}
	if out.Site != "docs" || out.Truncated {
		t.Fatalf("out wrong: %+v", out)
	}
	if api.getSiteChatSiteID != "site-1" {
		t.Errorf("slug not resolved to id: getSiteChatSiteID=%q, want site-1", api.getSiteChatSiteID)
	}
	l := out.ChatLog
	if l.ChatID != "chat-1" || l.Title != "Build log" || l.SourceTool != "claude_code" ||
		!l.PanelEnabled || l.MessageCount != 3 || l.CreatedAt != "2026-07-14T10:00:00Z" {
		t.Errorf("chat log wrong: %+v", l)
	}
	if len(out.Messages) != 3 {
		t.Fatalf("want 3 messages, got %d", len(out.Messages))
	}
	if m := out.Messages[0]; m.Seq != 1 || m.Role != "user" || m.Kind != "chat" || m.Meta != nil {
		t.Errorf("message[0] wrong: %+v", m)
	}
	// The action row's jsonb meta decodes into the structured shape.
	if m := out.Messages[1]; m.Kind != "action" || m.Meta == nil ||
		m.Meta.Action != "file_edit" || len(m.Meta.Paths) != 2 || m.Meta.Paths[1] != "style.css" {
		t.Errorf("action meta not decoded: %+v", m)
	}
}

func TestGetSiteChat_UnknownSite(t *testing.T) {
	svc := &Service{API: &fakeAPI{}}
	if _, err := svc.GetSiteChat(context.Background(), readTok, "ghost"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown site, got %v", err)
	}
}

func TestGetSiteChat_NoAttachedLog(t *testing.T) {
	// The site resolves, but it has no attached log: the API answers 404. Unlike the
	// slug-resolution path, GetSiteChat relays the raw API error rather than mapping
	// it to store.ErrNotFound, so the assertion is simply that it errors.
	api := &fakeAPI{
		listSitesResp:  []apiclient.SiteSummary{{ID: "site-1", Slug: "docs"}},
		getSiteChatErr: &apiclient.Error{Status: 404, Message: "no chat log attached"},
	}
	svc := &Service{API: api}
	if _, err := svc.GetSiteChat(context.Background(), readTok, "docs"); err == nil {
		t.Fatal("want an error for a site with no attached log")
	}
}

func TestGetSiteChat_TruncatedPastCap(t *testing.T) {
	orig := maxChatBytes
	maxChatBytes = 25 // fits the first message (20 bytes) but not also the second
	defer func() { maxChatBytes = orig }()

	api := siteChatFixture()
	svc := &Service{API: api}
	out, err := svc.GetSiteChat(context.Background(), readTok, "docs")
	if err != nil {
		t.Fatalf("GetSiteChat: %v", err)
	}
	if !out.Truncated {
		t.Fatal("expected Truncated=true past the size cap")
	}
	if len(out.Messages) != 1 || out.Messages[0].Seq != 1 {
		t.Errorf("expected only the first message under the cap, got %+v", out.Messages)
	}
}

// upload_skill's input schema must publish `files`/`folders` as plain arrays
// (see the deploy_site regression guard).
func TestUploadSkill_SchemaHasPlainTypes(t *testing.T) {
	s := inputSchema[uploadSkillIn]()
	files := s.Properties["files"]
	if files == nil || files.Type != "array" || len(files.Types) != 0 {
		t.Fatalf("files type = %q / %v, want plain \"array\"", files.Type, files.Types)
	}
	folders := s.Properties["folders"]
	if folders == nil || folders.Type != "array" || len(folders.Types) != 0 {
		t.Fatalf("folders type = %q / %v, want plain \"array\"", folders.Type, folders.Types)
	}
}

// writeAuthHint appends the LLM-actionable recovery guidance on the API's
// 401/403 (including the family-revocation explanation on 401) and leaves every
// other error untouched.
func TestWriteAuthHint(t *testing.T) {
	e401 := writeAuthHint(&apiclient.Error{Status: 401, Message: "unauthorized"})
	for _, want := range []string{"api 401", "family revocation", "re-authorize", "Settings → Connectors"} {
		if !strings.Contains(e401.Error(), want) {
			t.Errorf("401 hint missing %q; got: %s", want, e401.Error())
		}
	}
	// The original error stays unwrappable (callers can still errors.As it).
	var apiErr *apiclient.Error
	if !errors.As(e401, &apiErr) || apiErr.Status != 401 {
		t.Error("wrapped 401 must still unwrap to *apiclient.Error")
	}

	e403 := writeAuthHint(&apiclient.Error{Status: 403, Message: "admin only"})
	if !strings.Contains(e403.Error(), "admin/owner") {
		t.Errorf("403 hint missing role guidance; got: %s", e403.Error())
	}

	// Non-auth API errors and non-API errors pass through unchanged.
	e400 := &apiclient.Error{Status: 400, Message: "bad slug"}
	if got := writeAuthHint(e400); got != error(e400) {
		t.Errorf("400 must pass through unchanged; got: %v", got)
	}
	plain := errors.New("network sadness")
	if got := writeAuthHint(plain); got != plain {
		t.Errorf("plain error must pass through unchanged; got: %v", got)
	}
	if writeAuthHint(nil) != nil {
		t.Error("nil must pass through")
	}
}
