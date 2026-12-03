// Package cmd assembles the `dropway` CLI (cobra). Phase 1 ships `deploy`, which
// implements the full folder → live URL flow against the API:
// walk + hash → (create site) → prepare → upload
// only-missing blobs to presigned URLs → finalize → publish. The dry run (no
// --send) prints the plan without any network so it stays useful offline.
package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/danielpang/dropway/cli/internal/api"
	"github.com/danielpang/dropway/cli/internal/auth"
	"github.com/danielpang/dropway/cli/internal/manifest"
	"github.com/danielpang/dropway/internal/sitebuild"
	"github.com/danielpang/dropway/internal/slug"
)

// tokenEnv is the env var carrying an org-scoped API key (dw_live_...) for CI /
// non-interactive use. It takes precedence over a stored `dropway login`.
const tokenEnv = auth.APIKeyEnv

// newDeployCmd builds the `dropway deploy <dir>` command. clientFactory is
// injected so tests can supply a fake api.Client; the default builds the real
// HTTP client from flags + env.
func newDeployCmd(clientFactory func(baseURL, token string) api.Client) *cobra.Command {
	var (
		site      string
		siteID    string
		createNew bool
		baseURL   string
		send      bool
	)

	cmd := &cobra.Command{
		Use:   "deploy <dir | file>",
		Short: "Deploy a folder of static files, or a single file, to a live, access-controlled URL",
		Long: "Walk <dir>, compute a SHA-256 per file, and (with --send) run the full deploy:\n" +
			"  prepare → upload only-changed blobs → finalize → publish → print the live URL.\n" +
			"Given a single file instead, deploy it as a one-file site. A .jsx or .tsx component is\n" +
			"compiled first: its default export renders as the page, with React, Tailwind, shadcn/ui\n" +
			"and the packages listed in docs/single-file-deploys.md available. A .mmd Mermaid diagram\n" +
			"is built into a page that draws it. Any other file (.html, .md, .csv...) is served as\n" +
			"the site root.\n" +
			"Without --send it prints the plan (the manifest it would upload) with no network.\n" +
			"For --send, sign in first with `dropway login` (or set " + tokenEnv + " for CI).\n" +
			"Target a site with --site-id, or --new --site <slug>.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			dir := target
			out := cmd.OutOrStdout()

			// 0. A single file is staged in a temp dir, compiled first when it is a
			// component or diagram, which then deploys like any folder.
			if info, err := os.Stat(target); err == nil && !info.IsDir() {
				staged, cleanup, err := stageFile(target)
				if err != nil {
					return err
				}
				defer cleanup()
				if sitebuild.IsSource(target) {
					fmt.Fprintf(out, "Built %s into a static site\n", filepath.Base(target))
				}
				dir = staged
			}

			// 1. Build the manifest (local, no network).
			m, err := manifest.Build(dir)
			if err != nil {
				return err
			}
			if len(m.Files) == 0 {
				return fmt.Errorf("deploy: %q contains no files to deploy", target)
			}
			files := api.ManifestFromBuild(m)

			fmt.Fprintf(out, "Deploying %q\n  %s\n\n", target, m.Summary())

			// 2. Without --send, print the plan and stop (a dry run by design).
			if !send {
				printPlan(out, files)
				fmt.Fprintln(out, "\nThis was a dry run — nothing was uploaded and no site was created.")
				fmt.Fprintln(out, "To deploy for real, sign in once with `dropway login`, then re-run with --send:")
				fmt.Fprintf(out, "  dropway deploy %q --new --site <slug> --send   # create a new site\n", target)
				fmt.Fprintf(out, "  dropway deploy %q --site-id <id> --send        # deploy to an existing site\n", target)
				return nil
			}

			// 3. --send: resolve auth (DROPWAY_API_KEY, else the stored `dropway login`
			// credentials, refreshing as needed) + require a target site.
			ctx := context.Background()
			token, err := auth.Token(ctx, baseURL)
			if err != nil {
				return fmt.Errorf("deploy: %w", err)
			}
			if siteID == "" && !createNew {
				return fmt.Errorf("deploy: --send requires --site-id <id>, or --new --site <slug> to create one")
			}
			client := clientFactory(baseURL, token)

			// 3a. Create the site first if requested.
			if createNew {
				if site == "" {
					return fmt.Errorf("deploy: --new requires --site <slug>")
				}
				// Normalize the slug to the canonical grammar the API enforces (a
				// lowercase DNS label) instead of letting a loose value 400. Mirror
				// the dashboard's slugifier and tell the user when it changed, so the
				// created slug is never a silent surprise.
				normalized := slug.Slugify(site)
				if normalized == "" {
					return fmt.Errorf("deploy: --site %q has no usable slug characters (use lowercase letters, digits, and hyphens)", site)
				}
				if normalized != site {
					fmt.Fprintf(out, "Using site slug %q (normalized from %q)\n", normalized, site)
				}
				s, err := client.CreateSite(ctx, api.CreateSiteRequest{Slug: normalized})
				if err != nil {
					return fmt.Errorf("create site: %w", err)
				}
				siteID = s.ID
				fmt.Fprintf(out, "Created site %s (%s)\n", s.Slug, s.ID)
			}

			// 4. Prepare: learn which blobs need upload.
			prep, err := client.PrepareDeployment(ctx, siteID, api.PrepareRequest{Manifest: files})
			if err != nil {
				return fmt.Errorf("prepare: %w", err)
			}
			fmt.Fprintf(out, "Prepared: %d/%d blob(s) need upload\n", len(prep.Missing), len(files))

			// 5. Upload only the missing blobs to their presigned URLs.
			if err := uploadMissing(ctx, client, dir, m, prep); err != nil {
				return err
			}

			// 6. Finalize: server verifies blobs, writes the manifest + version.
			fin, err := client.FinalizeDeployment(ctx, siteID, api.FinalizeRequest{
				Manifest: files,
				Digest:   m.Digest,
			})
			if err != nil {
				return fmt.Errorf("finalize: %w", err)
			}
			fmt.Fprintf(out, "Finalized version %s (v%d)\n", fin.VersionID, fin.VersionNo)

			// 7. Publish: flip the pointer + project the route to the edge.
			pub, err := client.Publish(ctx, siteID, api.PublishRequest{VersionID: fin.VersionID})
			if err != nil {
				return fmt.Errorf("publish: %w", err)
			}
			if pub.LiveURL == "" {
				fmt.Fprintln(out, "\n✓ Deploy successful (the API returned no live URL — check the dashboard)")
				return nil
			}
			fmt.Fprintf(out, "\n✓ Deploy successful\n  Live at %s\n", pub.LiveURL)
			return nil
		},
	}

	cmd.Flags().StringVar(&site, "site", "", "site slug to create (with --new); loose input is normalized to a lowercase DNS label")
	cmd.Flags().StringVar(&siteID, "site-id", "", "existing site id to deploy to")
	cmd.Flags().BoolVar(&createNew, "new", false, "create a new site (requires --site <slug>)")
	cmd.Flags().StringVar(&baseURL, "api", defaultAPIBase(), "Dropway API base URL")
	cmd.Flags().BoolVar(&send, "send", false, "actually run the deploy (sign in first with `dropway login`)")
	return cmd
}

// stageFile writes a one-file site into a temp dir: the site internal/sitebuild
// builds from a component or diagram, otherwise the file itself under its base
// name. cleanup removes the dir.
func stageFile(path string) (dir string, cleanup func(), err error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return "", nil, fmt.Errorf("deploy: %w", err)
	}
	name := filepath.Base(path)
	files := []sitebuild.File{{Path: name, Data: src}}
	if sitebuild.IsSource(path) {
		files, err = sitebuild.Build(name, src)
		sitebuild.Cleanup()
		if err != nil {
			return "", nil, fmt.Errorf("deploy: build %s:\n%w", name, err)
		}
	}
	dir, err = os.MkdirTemp("", "dropway-deploy-")
	if err != nil {
		return "", nil, fmt.Errorf("deploy: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", nil, fmt.Errorf("deploy: %w", err)
		}
		if err := os.WriteFile(p, f.Data, 0o644); err != nil {
			return "", nil, fmt.Errorf("deploy: %w", err)
		}
	}
	return dir, cleanup, nil
}

// printPlan writes the manifest the deploy would upload (the dry-run output).
func printPlan(out interface{ Write([]byte) (int, error) }, files []api.ManifestFile) {
	fmt.Fprintf(out, "Manifest (%d files):\n", len(files))
	for _, f := range files {
		fmt.Fprintf(out, "  %s  %s  (%d bytes, %s)\n", f.SHA256[:12], f.Path, f.Size, f.ContentType)
	}
}

// defaultAPIBase resolves the API base from DROPWAY_API or the production default.
func defaultAPIBase() string {
	if v := os.Getenv("DROPWAY_API"); v != "" {
		return v
	}
	return "https://api.dropway.dev"
}

// defaultClientFactory builds the real HTTP client.
func defaultClientFactory(baseURL, token string) api.Client {
	return &api.HTTPClient{BaseURL: baseURL, Token: token}
}
