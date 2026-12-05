-- SPDX-License-Identifier: FSL-1.1-Apache-2.0
--
-- db/sqlc/query.sql
--
-- Typed queries for the Go API's `app` schema. sqlc generates a method per
-- annotated query into services/api/internal/store/db. Every query here runs
-- inside a per-request transaction that has already executed the SET LOCAL
-- tenant GUCs (see internal/store + internal/middleware/rlstx), so RLS scopes
-- each statement to the active org.
--
-- Every tenant-table query ALSO carries an explicit org_id predicate bound from
-- the verified Tenant. RLS is the backstop, not the only filter: a misconfigured
-- runtime role (e.g. a BYPASSRLS user in DATABASE_URL) silently disables RLS,
-- and in July 2026 exactly that leaked cross-tenant reads in production. The
-- explicit predicate keeps queries correctly scoped even when RLS is inert.

-- ===========================================================================
-- org provisioning
-- ===========================================================================

-- name: EnsureOrgMeta :exec
-- Idempotent upsert of the app-side org anchor (PK = Better Auth organization.id).
-- ON CONFLICT DO NOTHING keeps a re-provision a no-op (the dashboard may call
-- ensure-org on every request).
INSERT INTO app.org_meta (id)
VALUES ($1)
ON CONFLICT (id) DO NOTHING;

-- name: EnsureOrgUsage :exec
-- Idempotent upsert of the per-org counter row backing the quota gate.
INSERT INTO app.org_usage (org_id)
VALUES ($1)
ON CONFLICT (org_id) DO NOTHING;

-- name: GetOrgMeta :one
SELECT id, plan_tier, allow_external_sharing, default_visibility, created_at, mcp_enabled, api_keys_enabled
FROM app.org_meta
WHERE id = $1;

-- name: GetOrgUsage :one
SELECT org_id, members_count, sites_count, updated_at
FROM app.org_usage
WHERE org_id = $1;

-- name: IncSiteCount :one
-- Bump the org's sites_count counter, returning the new value. Run inside the
-- create-site tx after the row is inserted.
UPDATE app.org_usage
SET sites_count = sites_count + 1,
    updated_at  = now()
WHERE org_id = $1
RETURNING sites_count;

-- name: GetPlanTier :one
-- The org's live entitlement tier (the authoritative cap-check input). In the
-- hosted build org_meta.plan_tier is synced from billing.subscriptions by the
-- Stripe webhook; in self-host it stays 'free' but the Unlimited provider ignores
-- it. Returns 'free' when the org row is somehow absent (fail-soft default).
SELECT COALESCE(
    (SELECT plan_tier FROM app.org_meta WHERE id = $1),
    'free'
)::text AS plan_tier;

-- name: LockOrgSiteQuota :exec
-- Serialize concurrent site creates for the SAME org: take a transaction-scoped
-- advisory lock keyed by hashtext(org||':sites'). Held until the create-site tx
-- commits/rolls back, it makes the COUNT → policy check → INSERT a critical
-- section, so two racing creates anywhere in the org can't both read current=N and
-- both insert (the TOCTOU the per-ORG cap must not allow). Advisory locks are
-- independent of RLS and of row locks, so this needs no rows to exist yet.
SELECT pg_advisory_xact_lock(hashtext($1::text || ':sites'));

-- name: CountSitesForOrg :one
-- The number of sites in the active org (the per-ORG cap input, POOLED across all
-- members — seats are free, so the lever is org site count). Read under the
-- advisory lock above; RLS already scopes it to the active org and we filter by
-- org_id to be explicit.
SELECT count(*)::bigint AS n
FROM app.sites
WHERE org_id = $1;

-- name: LockOrgMemberQuota :exec
-- Serialize the members-cap preflight for an org: a transaction-scoped advisory
-- lock keyed by hashtext(org||':members'). Best-effort server-side enforcement on
-- OUR code path (Better Auth actually inserts the member row), so the lock just
-- makes our COUNT → policy check coherent under concurrent preflights.
SELECT pg_advisory_xact_lock(hashtext($1::text || ':members'));

-- ===========================================================================
-- storage metering: org_blobs ledger + org_usage counter
-- ===========================================================================

-- name: LockOrgStorageQuota :exec
-- Serialize concurrent deploys' storage accounting for an org: a transaction-scoped
-- advisory lock keyed by hashtext(org||':storage'), so the GetOrgStorage → cap check
-- → ledger INSERT → counter UPDATE is a critical section (the same TOCTOU guard the
-- site cap uses). Held until the deploy tx commits/rolls back.
SELECT pg_advisory_xact_lock(hashtext($1::text || ':storage'));

-- name: GetOrgStorage :one
-- The org's current stored bytes (the storage cap-check input). 0 when the
-- org_usage row is somehow absent (fail-soft, like GetPlanTier).
SELECT COALESCE(
    (SELECT storage_bytes FROM app.org_usage WHERE org_id = $1),
    0
)::bigint AS storage_bytes;

-- name: InsertOrgBlob :one
-- Record a content-addressed blob as stored for the org. Dedup-aware: ON CONFLICT
-- DO NOTHING means a blob already present for the org is NOT re-counted — RETURNING
-- yields a row (the size) ONLY when the blob is genuinely new, so the caller sums
-- the returned sizes as the storage delta. No row (pgx.ErrNoRows) = already stored.
INSERT INTO app.org_blobs (org_id, content_hash, size_bytes)
VALUES ($1, $2, $3)
ON CONFLICT (org_id, content_hash) DO NOTHING
RETURNING size_bytes;

-- name: AddOrgStorage :exec
-- Increment the org's running storage total by the new-blob delta (called once per
-- deploy with the sum of genuinely-new blob sizes).
UPDATE app.org_usage
SET storage_bytes = storage_bytes + sqlc.arg(delta)::bigint,
    updated_at = now()
WHERE org_id = sqlc.arg(org_id);

-- name: DeleteOrgBlob :one
-- Drop a blob's ledger row when GC removes the orphaned R2 object; RETURNING the
-- size lets the caller decrement the running total. No row = it wasn't in the
-- ledger (e.g. uploaded before metering existed) → nothing to decrement.
DELETE FROM app.org_blobs
WHERE org_id = $1 AND content_hash = $2
RETURNING size_bytes;

-- name: SubOrgStorage :exec
-- Decrement the org's running storage total by the freed bytes (GC). GREATEST(0,…)
-- floors at zero so a reconciliation skew can never make the counter negative.
UPDATE app.org_usage
SET storage_bytes = GREATEST(0, storage_bytes - sqlc.arg(delta)::bigint),
    updated_at = now()
WHERE org_id = sqlc.arg(org_id);

-- name: RecomputeOrgStorage :exec
-- Reconcile the running total to the authoritative ledger sum (the cheap drift
-- fix; a deeper audit lists R2 to prune ledger rows orphaned by a crashed GC).
UPDATE app.org_usage
SET storage_bytes = COALESCE(
        (SELECT SUM(b.size_bytes) FROM app.org_blobs b WHERE b.org_id = $1), 0),
    updated_at = now()
WHERE app.org_usage.org_id = $1;

-- ===========================================================================
-- sites
-- ===========================================================================

-- name: CreateSite :one
INSERT INTO app.sites (org_id, slug, owner_user_id, access_mode, resource_kind, title, feed_visible)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind;

-- name: GetSite :one
SELECT id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind
FROM app.sites
WHERE id = $1 AND org_id = $2;

-- name: DeleteSite :one
-- Remove a site. Its versions, host_routes, domains, access policy, allowlist,
-- AI sessions, and site-scoped API keys cascade at the DB level; comments/votes
-- (polymorphic) are cleaned separately in the same tx. RETURNING detects an
-- RLS-invisible / absent row as a no-rows miss (-> ErrNotFound). Orphaned blobs
-- are reclaimed by the background GC (the deleted versions drop out of its
-- retained set), the same path that prunes old versions.
DELETE FROM app.sites
WHERE id = $1 AND org_id = $2
RETURNING id;

-- name: GetSiteStorageBytes :one
-- LOGICAL storage of a single site = the byte size of its CURRENT (live) version
-- (site_versions.size_bytes, the sum of that version's file sizes). A site with no
-- live version is 0. "Logical" means NOT deduplicated across sites/versions: a file
-- shipped by two sites counts in both, the same per-folder model Dropbox/Drive use.
-- RLS scopes the read to the active org.
SELECT COALESCE(v.size_bytes, 0)::bigint AS bytes
FROM app.sites s
LEFT JOIN app.site_versions v ON v.id = s.current_version_id
WHERE s.id = $1 AND s.org_id = $2;

-- name: ListSiteStorageForOrg :many
-- LOGICAL storage per site for the active org (the current-version size of each
-- site, 0 when it has no live version) paired with the owning user, so the caller
-- can show per-site usage AND aggregate it per user. Same non-deduplicated model as
-- GetSiteStorageBytes. RLS scopes the read to the active org.
SELECT
    s.id            AS site_id,
    s.owner_user_id AS owner_user_id,
    COALESCE(v.size_bytes, 0)::bigint AS bytes
FROM app.sites s
LEFT JOIN app.site_versions v ON v.id = s.current_version_id
WHERE s.org_id = $1
ORDER BY s.created_at DESC;

-- name: ListSites :many
SELECT id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind
FROM app.sites
WHERE org_id = $1
ORDER BY created_at DESC;

-- name: ListFeedSites :many
-- The org feed's SITE posts: every site in the active org that is feed-visible
-- (not private), newest first (older sites sink to the bottom). Each row carries
-- its net vote score, the CALLER's own vote ($1 = caller user id; 0 when they
-- haven't voted), and its comment count, so the feed renders the up/down controls
-- + counts in one query (no N+1). Votes/comments are polymorphic (subject_type =
-- 'site'). RLS scopes every read to the active org.
SELECT
    sqlc.embed(s),
    COALESCE((SELECT SUM(v.value) FROM app.post_votes v WHERE v.subject_type = 'site' AND v.subject_id = s.id), 0)::bigint AS score,
    COALESCE((SELECT mv.value FROM app.post_votes mv WHERE mv.subject_type = 'site' AND mv.subject_id = s.id AND mv.user_id = $1), 0)::int AS my_vote,
    COALESCE((SELECT COUNT(*) FROM app.post_comments c WHERE c.subject_type = 'site' AND c.subject_id = s.id), 0)::bigint AS comment_count
FROM app.sites s
WHERE s.feed_visible AND s.org_id = sqlc.arg(org_id)
ORDER BY s.created_at DESC;

-- name: ListFeedSkills :many
-- The org feed's SKILL posts: every skill in the active org that is feed-visible,
-- newest first, each carrying its current-version size, net vote score, the
-- caller's own vote ($1), and its comment count (subject_type = 'skill'). Skills
-- that never finalized an upload (no current version) are shown only to their
-- owner, so half-finished uploads don't clutter the feed. RLS scopes every read.
SELECT
    sqlc.embed(sk),
    COALESCE(ver.size_bytes, 0)::bigint AS size_bytes,
    COALESCE(ver.version_no, 0)::int AS version,
    COALESCE((SELECT SUM(v.value) FROM app.post_votes v WHERE v.subject_type = 'skill' AND v.subject_id = sk.id), 0)::bigint AS score,
    COALESCE((SELECT mv.value FROM app.post_votes mv WHERE mv.subject_type = 'skill' AND mv.subject_id = sk.id AND mv.user_id = $1), 0)::int AS my_vote,
    COALESCE((SELECT COUNT(*) FROM app.post_comments c WHERE c.subject_type = 'skill' AND c.subject_id = sk.id), 0)::bigint AS comment_count
FROM app.skills sk
LEFT JOIN app.skill_versions ver ON ver.id = sk.current_version_id
WHERE sk.feed_visible
  AND sk.org_id = sqlc.arg(org_id)
  AND (sk.current_version_id IS NOT NULL OR sk.owner_user_id = $1::uuid)
ORDER BY sk.created_at DESC;

-- name: UpsertPostVote :exec
-- Cast (or change) the caller's vote on a feed post (site or skill). One row per
-- (subject_type, subject_id, user); a flip from up to down overwrites value. RLS
-- scopes the write to the active org.
INSERT INTO app.post_votes (subject_type, subject_id, org_id, user_id, value)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (subject_type, subject_id, user_id) DO UPDATE
SET value = EXCLUDED.value, updated_at = now()
WHERE app.post_votes.org_id = EXCLUDED.org_id;

-- name: DeletePostVote :exec
-- Remove the caller's vote on a feed post (un-vote). RLS scopes the delete to the org.
DELETE FROM app.post_votes
WHERE subject_type = $1 AND subject_id = $2 AND user_id = $3 AND org_id = $4;

-- name: GetPostVoteScore :one
-- A feed post's net vote score (sum of +1/-1). RLS scopes the read to the org.
SELECT COALESCE(SUM(value), 0)::bigint AS score
FROM app.post_votes
WHERE subject_type = $1 AND subject_id = $2 AND org_id = $3;

-- name: DeletePostVotesForSubject :exec
-- Drop every vote on a subject (called when the site/skill itself is deleted,
-- since the polymorphic table can't FK-cascade to two parents).
DELETE FROM app.post_votes
WHERE subject_type = $1 AND subject_id = $2 AND org_id = $3;

-- name: DeletePostCommentsForSubject :exec
-- Drop every comment on a subject (called on the subject's delete; see above).
DELETE FROM app.post_comments
WHERE subject_type = $1 AND subject_id = $2 AND org_id = $3;

-- name: SetSiteFeedVisible :one
-- Mark a site shared-to-feed (true) or private/off-feed (false). RLS scopes the
-- UPDATE to the active org; the handler additionally restricts it to the site's
-- owner or an org admin/owner. Does NOT touch access_mode, so the edge projection
-- is unaffected (feed visibility is the discovery axis, not the access axis).
UPDATE app.sites
SET feed_visible = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind;

-- name: SetSiteFeedMeta :one
-- Set a site's human feed metadata (title + description). Empty strings are passed
-- as NULL by the caller so "clear it" round-trips to a null column. RLS scopes the
-- UPDATE to the active org; the handler restricts it to the owner or an org admin.
UPDATE app.sites
SET title       = $2,
    description  = $3
WHERE id = $1 AND org_id = $4
RETURNING id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind;

-- name: SetCurrentVersion :exec
-- Flip the live-version pointer (publish / rollback). RLS guarantees we can only
-- touch our own org's site; we also re-check the version belongs to the site.
UPDATE app.sites
SET current_version_id = $2
WHERE id = $1 AND org_id = $3;

-- ===========================================================================
-- site_comments — org-internal discussion on a shared site, with @mentions
-- ===========================================================================

-- name: CreatePostComment :one
-- Add a comment to a feed post (site or skill). mentioned_user_ids is the set of
-- tagged org users (identity ids). RLS scopes the INSERT to the active org (the
-- WITH CHECK clause on the tenant policy rejects a row whose org_id isn't the
-- active tenant).
INSERT INTO app.post_comments (org_id, subject_type, subject_id, author_user_id, body, mentioned_user_ids)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, org_id, subject_type, subject_id, author_user_id, body, mentioned_user_ids, created_at;

-- name: ListPostComments :many
-- A feed post's comment thread, displayed oldest-first (top-to-bottom like a
-- conversation) but BOUNDED to the most recent $3 comments so a long thread can't
-- load an unbounded result. RLS scopes the read to the active org; the
-- (subject_type, subject_id, created_at) index backs both orderings.
SELECT id, org_id, subject_type, subject_id, author_user_id, body, mentioned_user_ids, created_at
FROM (
    SELECT id, org_id, subject_type, subject_id, author_user_id, body, mentioned_user_ids, created_at
    FROM app.post_comments
    WHERE subject_type = $1 AND subject_id = $2 AND org_id = $4
    ORDER BY created_at DESC, id DESC
    LIMIT $3
) recent
ORDER BY created_at ASC, id ASC;

-- ===========================================================================
-- site_versions
-- ===========================================================================

-- name: NextVersionNo :one
-- The next monotonic version number for a site (1 on the first deploy).
SELECT COALESCE(MAX(version_no), 0) + 1 AS next_version_no
FROM app.site_versions
WHERE site_id = $1 AND org_id = $2;

-- name: CreateSiteVersion :one
INSERT INTO app.site_versions (
    org_id, site_id, version_no, status, r2_prefix, content_hash, size_bytes, created_by, created_via
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id, org_id, site_id, version_no, status, r2_prefix, content_hash, size_bytes, created_by, created_at, created_via, preview_expires_at;

-- name: GetSiteVersion :one
SELECT id, org_id, site_id, version_no, status, r2_prefix, content_hash, size_bytes, created_by, created_at, created_via, preview_expires_at
FROM app.site_versions
WHERE id = $1 AND org_id = $2;

-- name: GetSiteVersionByContentHash :one
-- Used to make a re-deploy of identical content idempotent (the per-site
-- content_hash unique constraint backs this).
SELECT id, org_id, site_id, version_no, status, r2_prefix, content_hash, size_bytes, created_by, created_at, created_via, preview_expires_at
FROM app.site_versions
WHERE site_id = $1 AND content_hash = $2 AND org_id = $3;

-- name: ListSiteVersions :many
SELECT id, org_id, site_id, version_no, status, r2_prefix, content_hash, size_bytes, created_by, created_at, created_via, preview_expires_at
FROM app.site_versions
WHERE site_id = $1 AND org_id = $2
ORDER BY version_no DESC;

-- ===========================================================================
-- host_routes (global host registry — the cross-tenant hijack guard)
-- ===========================================================================

-- name: InsertHostRoute :exec
-- Reserve a GLOBAL host for (org, site) inside the CreateSite tx. The PRIMARY KEY
-- on host means a host already owned by ANY org raises 23505 (unique_violation),
-- which the store surfaces as ErrHostTaken so the whole tx rolls back. RLS scopes
-- the row to the active org for later SELECT/UPDATE/DELETE, but the PK guard is
-- global regardless of RLS visibility.
INSERT INTO app.host_routes (host, org_id, site_id)
VALUES ($1, $2, $3);

-- name: GetHostRoute :one
-- Read the host's owning (org, site). Under the per-tx RLS tenant context this
-- returns a row ONLY if the active org owns the host; another org's row (or an
-- absent host) is a no-rows miss. Used by Publish / the projection writers to
-- assert the publishing site OWNS the host before writing route:<host>.
SELECT host, org_id, site_id, created_at, kind, version_id, expires_at
FROM app.host_routes
WHERE host = $1 AND org_id = $2;

-- name: ListHostRoutesForSite :many
-- Every host registered for a site in the GLOBAL registry — the canonical
-- <slug>.dropwaycontent.com host AND every verified custom-domain host. RLS
-- scopes the rows to the active org, so a caller only ever sees its own site's
-- hosts. An access-mode / policy change must rewrite EVERY one of these routes
-- (not just the canonical one), or a verified custom host keeps serving at the
-- OLD access_mode after the policy tightened (revocation).
SELECT host, org_id, site_id, created_at, kind, version_id, expires_at
FROM app.host_routes
WHERE site_id = $1 AND org_id = $2
ORDER BY host;

-- ===========================================================================
-- projection rebuild (the "KV is rebuildable from Postgres" invariant)
-- ===========================================================================

-- name: ListPublishedSitesForRebuild :many
-- Every site that currently has a live version, joined to that version's
-- access_mode source (the site row). Drives projection.RebuildFromDB: Postgres
-- is authoritative, the KV/D1 projection is a rebuildable cache.
SELECT
    s.id            AS site_id,
    s.org_id        AS org_id,
    s.slug          AS slug,
    s.access_mode   AS access_mode,
    s.current_version_id AS version_id
FROM app.sites s
WHERE s.current_version_id IS NOT NULL AND s.org_id = $1
ORDER BY s.created_at;

-- ===========================================================================
-- access policy (Phase 2) — per-site gating config
-- ===========================================================================

-- name: SetSiteAccessMode :exec
-- Flip a site's access_mode (the source for the edge RouteValue). RLS scopes the
-- UPDATE to the active org; the external-sharing trigger (0004) rejects 'public'
-- under a false org policy.
UPDATE app.sites
SET access_mode = $2
WHERE id = $1 AND org_id = $3;

-- name: UpsertSiteAccessPolicy :one
-- Insert or replace the per-site access policy (one row per site, PK = site_id).
-- password_hash is non-null only for mode='password'; expires_at is optional. The
-- unlisted column is no longer written (the option was removed): new rows take its
-- default and existing rows keep their value. The policy-mirror external-sharing
-- trigger (0004) rejects mode='public' under a false org policy.
INSERT INTO app.site_access_policy (site_id, org_id, mode, password_hash, expires_at, updated_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (site_id) DO UPDATE
SET mode          = EXCLUDED.mode,
    password_hash = EXCLUDED.password_hash,
    expires_at    = EXCLUDED.expires_at,
    updated_at    = now()
WHERE app.site_access_policy.org_id = EXCLUDED.org_id
RETURNING site_id, org_id, mode, password_hash, expires_at, unlisted, updated_at;

-- name: GetSiteAccessPolicy :one
SELECT site_id, org_id, mode, password_hash, expires_at, unlisted, updated_at
FROM app.site_access_policy
WHERE site_id = $1 AND org_id = $2;

-- ===========================================================================
-- allowlist (Phase 2)
-- ===========================================================================

-- name: UpsertAllowlistEntry :one
-- Add (or re-add) an email grant to a site's allowlist. is_external marks an
-- email whose domain is not an org verified domain; the external-sharing trigger
-- (0004) rejects is_external=true under a false org policy. Re-adding an email
-- resets it to a fresh pending (unclaimed) grant.
INSERT INTO app.allowlist_entries (org_id, site_id, email, is_external)
VALUES ($1, $2, $3, $4)
ON CONFLICT (site_id, email) DO UPDATE
SET is_external        = EXCLUDED.is_external,
    claimed_at         = NULL,
    claimed_by_user_id = NULL
WHERE app.allowlist_entries.org_id = EXCLUDED.org_id
RETURNING id, org_id, site_id, email, is_external, claimed_at, claimed_by_user_id, created_at;

-- name: DeleteAllowlistEntry :exec
DELETE FROM app.allowlist_entries
WHERE site_id = $1 AND email = $2 AND org_id = $3;

-- name: ListAllowlistEntries :many
SELECT id, org_id, site_id, email, is_external, claimed_at, claimed_by_user_id, created_at
FROM app.allowlist_entries
WHERE site_id = $1 AND org_id = $2
ORDER BY created_at;

-- name: GetAllowlistEntryByEmail :one
-- Look up a grant by (site, email) for the authz claim path.
SELECT id, org_id, site_id, email, is_external, claimed_at, claimed_by_user_id, created_at
FROM app.allowlist_entries
WHERE site_id = $1 AND email = $2 AND org_id = $3;

-- name: ClaimAllowlistEntry :exec
-- Claim a pending grant for the first verified account that matches it: set
-- claimed_at + claimed_by_user_id. Idempotent — re-claiming by the same user is a
-- no-op; we only set claim fields when still unclaimed so the original claimant
-- and timestamp are preserved.
UPDATE app.allowlist_entries
SET claimed_at         = COALESCE(claimed_at, now()),
    claimed_by_user_id = COALESCE(claimed_by_user_id, $2)
WHERE id = $1 AND org_id = $3;

-- ===========================================================================
-- domains (Phase 2) — Cloudflare-for-SaaS custom hostnames
-- ===========================================================================

-- name: InsertDomain :one
-- Reserve a custom hostname for a site. hostname is GLOBALLY UNIQUE, so a
-- conflicting insert from any org raises 23505 (surfaced as ErrHostTaken). Stores
-- the Cloudflare custom-hostname id + the DCV record to surface to the user.
INSERT INTO app.domains (org_id, site_id, hostname, verify_status, tls_status, cf_hostname_id, dcv_record)
VALUES ($1, $2, $3, 'pending', 'pending', $4, $5)
RETURNING id, org_id, site_id, hostname, verify_status, tls_status, cf_hostname_id, dcv_record, created_at;

-- name: GetDomain :one
SELECT id, org_id, site_id, hostname, verify_status, tls_status, cf_hostname_id, dcv_record, created_at
FROM app.domains
WHERE id = $1 AND org_id = $2;

-- name: ListDomainsForSite :many
SELECT id, org_id, site_id, hostname, verify_status, tls_status, cf_hostname_id, dcv_record, created_at
FROM app.domains
WHERE site_id = $1 AND org_id = $2
ORDER BY created_at;

-- name: UpdateDomainStatus :one
-- Advance the custom-domain state machine (pending → verifying → verified/failed)
-- and the TLS status from a Cloudflare Status() poll.
UPDATE app.domains
SET verify_status = $2,
    tls_status    = $3
WHERE id = $1 AND org_id = $4
RETURNING id, org_id, site_id, hostname, verify_status, tls_status, cf_hostname_id, dcv_record, created_at;

-- name: DeleteDomain :one
-- Remove a custom domain, returning its hostname + cf_hostname_id so the caller can
-- also drop the global host route (so serve/edge stop resolving the host) and delete
-- the Cloudflare custom hostname. RLS scopes the delete to the active org.
DELETE FROM app.domains
WHERE id = $1 AND org_id = $2
RETURNING id, org_id, site_id, hostname, cf_hostname_id;

-- ===========================================================================
-- host_routes (Phase 2) — register/unregister a custom host in the global registry
-- ===========================================================================

-- name: UpsertHostRoute :exec
-- Register a host → (org, site) in the GLOBAL registry. Used when a custom domain
-- verifies (the content host is the custom hostname). PK on host enforces global
-- uniqueness; a conflict with another org raises 23505 (ErrHostTaken). ON CONFLICT
-- updates only when the row is already owned by THIS (org, site) — a different
-- owner can never be overwritten because RLS makes its row invisible to UPDATE, so
-- the ON CONFLICT target row isn't visible and the upsert raises instead.
INSERT INTO app.host_routes (host, org_id, site_id, kind)
VALUES ($1, $2, $3, 'custom')
ON CONFLICT (host) DO UPDATE
SET site_id = EXCLUDED.site_id,
    kind    = EXCLUDED.kind
WHERE app.host_routes.org_id = EXCLUDED.org_id;

-- name: DeleteHostRoute :exec
DELETE FROM app.host_routes WHERE host = $1 AND org_id = $2;

-- ===========================================================================
-- host resolution (Phase 2) — resolve a content host → owning site (for /authz)
-- ===========================================================================

-- name: ResolveSiteByHostRoute :one
-- Resolve a content host (the *.dropwaycontent.com label OR a verified custom
-- host) to its owning site via the global host registry, returning the site's
-- access fields. Runs under RLS so only the active org's hosts resolve — the
-- /authz mint sets the tenant from the resolved org first (see store.AuthzContext).
SELECT
    hr.host       AS host,
    s.id          AS site_id,
    s.org_id      AS org_id,
    s.slug        AS slug,
    s.access_mode AS access_mode,
    COALESCE(hr.version_id, s.current_version_id) AS version_id
FROM app.host_routes hr
JOIN app.sites s ON s.id = hr.site_id
WHERE hr.host = $1 AND hr.org_id = $2 AND s.org_id = $2;

-- ===========================================================================
-- org policy (Phase 2) — allow_external_sharing toggle + reconcile
-- ===========================================================================

-- name: SetAllowExternalSharing :exec
-- Toggle the org's external-sharing policy (admin/owner only, enforced in Go).
UPDATE app.org_meta
SET allow_external_sharing = $2
WHERE id = $1;

-- name: SetMcpEnabled :exec
-- Toggle whether the Dropway MCP server may serve this org (admin/owner only,
-- enforced in Go). The MCP resource server ALSO re-checks org_meta.mcp_enabled per
-- request, so disabling takes effect immediately even for already-issued tokens.
UPDATE app.org_meta
SET mcp_enabled = $2
WHERE id = $1;

-- name: SetApiKeysEnabled :exec
-- Flip the org-wide API-keys kill switch (admin/owner only, enforced in Go). The
-- key auth boundary re-checks org_meta.api_keys_enabled on every keyed request, so
-- disabling 401s every org key immediately; management endpoints keep working so
-- admins can still list and revoke.
UPDATE app.org_meta
SET api_keys_enabled = $2
WHERE id = $1;

-- name: ListPublicSitesForOrg :many
-- Every site in the active org whose access_mode = 'public' (used by the reconcile
-- on disabling external sharing: these are downgraded to org_only).
SELECT id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind
FROM app.sites
WHERE access_mode = 'public' AND org_id = $1
ORDER BY created_at;

-- name: DeleteExternalAllowlistEntriesForOrg :exec
-- Remove every external-email allowlist grant in the active org (reconcile on
-- disabling external sharing — revoke external access).
DELETE FROM app.allowlist_entries
WHERE is_external = true AND org_id = $1;

-- NOTE: resolving a content host → owning site via the RLS-bypassing
-- app.resolve_host() SECURITY DEFINER function (migration 0006) is done with raw
-- pgx in the store (store.resolveHost), NOT sqlc: sqlc cannot infer column types
-- from a RETURNS TABLE function (it emits interface{}). The store scans the known
-- types directly. See services/api/internal/store/authz.go.

-- ===========================================================================
-- audit_log (Phase 4) — append-only record of sensitive actions
-- ===========================================================================

-- name: WriteAuditLog :one
-- Append an audit row for a sensitive mutation. Runs inside the SAME RLS tenant
-- tx as the action it records (org-scoped by the per-tx GUC + the explicit org_id),
-- so an audit write can never land under the wrong tenant. actor_user is the verified
-- user id (null for a token actor); actor_token is the id of the non-session
-- credential when a token drove the action; metadata is freeform jsonb;
-- ip/request_id/trace_id carry the request provenance.
INSERT INTO app.audit_log (
    org_id, actor_user, actor_token, action, target, metadata, ip, request_id, trace_id
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id, org_id, actor_user, actor_token, action, target, metadata, ip, request_id, trace_id, created_at;

-- ===========================================================================
-- R2 version GC (Phase 4) — versions to retain per org
-- ===========================================================================

-- name: ListVersionsForGC :many
-- Every version of every site in the active org, newest first within each site,
-- flagged with whether it is the site's CURRENT (live) version. Drives the R2
-- version GC retention policy (keep current + last N, plus versions whose
-- preview deadline is still inside the recreate window): the GC groups by site,
-- keeps those versions, reads their manifests to collect referenced blob shas,
-- and deletes every org blob not in that set. RLS scopes the rows to the active
-- org. r2_prefix + id locate the manifest object. preview_expires_at is the
-- version's preview deadline (NULL = no preview); the GC pins it so a live or
-- recently expired preview can still be served and re-created.
SELECT
    v.id                  AS version_id,
    v.site_id             AS site_id,
    v.version_no          AS version_no,
    v.r2_prefix           AS r2_prefix,
    v.created_via         AS created_via,
    v.created_at          AS created_at,
    v.preview_expires_at  AS preview_expires_at,
    (s.current_version_id IS NOT NULL AND s.current_version_id = v.id) AS is_current
FROM app.site_versions v
JOIN app.sites s ON s.id = v.site_id
WHERE v.org_id = $1 AND s.org_id = $1
ORDER BY v.site_id, v.version_no DESC;

-- name: ListAuditLog :many
-- Page the active org's audit log newest-first. RLS scopes the read to the org; the
-- (org_id, created_at DESC) index backs the order. Keyset-free LIMIT/OFFSET paging is
-- adequate for an admin audit viewer (small N per page).
SELECT id, org_id, actor_user, actor_token, action, target, metadata, ip, request_id, trace_id, created_at
FROM app.audit_log
WHERE org_id = $3
ORDER BY created_at DESC, id DESC
LIMIT $1 OFFSET $2;

-- ===========================================================================
-- skills (migration 0008) — org-wide skill sharing
-- ===========================================================================

-- name: LockOrgSkillQuota :exec
-- Serialize concurrent skill creates for the SAME org (the same COUNT → policy →
-- INSERT critical section the site cap uses).
SELECT pg_advisory_xact_lock(hashtext($1::text || ':skills'));

-- name: CountSkillsForOrg :one
SELECT count(*)::bigint AS n
FROM app.skills
WHERE org_id = $1;

-- name: CreateSkill :one
INSERT INTO app.skills (org_id, slug, owner_user_id, title, description)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, org_id, slug, owner_user_id, title, description, current_version_id, feed_visible, created_at, allow_member_edits;

-- name: CreateSeedSkill :one
-- Insert a preset seed skill, or DO NOTHING if the org already has that slug
-- (a real user's skill, or this seed from a prior attempt). ON CONFLICT means a
-- collision never raises 23505 and aborts the seeding transaction; a no-rows
-- result tells the caller to inspect the existing row and skip it unless it is
-- our own seed.
INSERT INTO app.skills (org_id, slug, owner_user_id, title, description)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (org_id, slug) DO NOTHING
RETURNING id, org_id, slug, owner_user_id, title, description, current_version_id, feed_visible, created_at, allow_member_edits;

-- name: GetSkill :one
-- Embeds the full skill row plus its current version's size (0 when unset), so
-- reads never N+1 a per-skill version lookup.
SELECT sqlc.embed(sk),
       COALESCE(v.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(v.version_no, 0)::int AS version
FROM app.skills sk
LEFT JOIN app.skill_versions v ON v.id = sk.current_version_id
WHERE sk.id = $1 AND sk.org_id = $2;

-- name: GetSkillBySlug :one
SELECT sqlc.embed(sk),
       COALESCE(v.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(v.version_no, 0)::int AS version
FROM app.skills sk
LEFT JOIN app.skill_versions v ON v.id = sk.current_version_id
WHERE sk.slug = $1 AND sk.org_id = $2;

-- name: ListSkills :many
-- Search + filter the active org's skills. q matches slug/title/description
-- (ILIKE, '' = no text filter); folder_slug restricts to members of that folder
-- ('' = any); presets_only additionally requires the membership's is_preset flag.
-- Skills that have never finalized an upload (no current version) are visible
-- only to their owner (caller_id), so half-finished uploads don't clutter the
-- org listing. RLS scopes every read to the active org.
SELECT sqlc.embed(sk),
       COALESCE(v.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(v.version_no, 0)::int AS version
FROM app.skills sk
LEFT JOIN app.skill_versions v ON v.id = sk.current_version_id
WHERE sk.org_id = sqlc.arg(org_id)
  AND (sk.current_version_id IS NOT NULL OR sk.owner_user_id = sqlc.arg(caller_id)::uuid)
  AND (
        sqlc.arg(q)::text = ''
        OR sk.slug ILIKE '%' || sqlc.arg(q) || '%'
        OR COALESCE(sk.title, '') ILIKE '%' || sqlc.arg(q) || '%'
        OR COALESCE(sk.description, '') ILIKE '%' || sqlc.arg(q) || '%'
      )
  AND (
        (sqlc.arg(folder_slug)::text = '' AND NOT sqlc.arg(presets_only)::boolean)
        OR EXISTS (
            SELECT 1
            FROM app.skill_folder_items fi
            JOIN app.skill_folders f ON f.id = fi.folder_id
            WHERE fi.skill_id = sk.id
              AND fi.org_id = sqlc.arg(org_id) AND f.org_id = sqlc.arg(org_id)
              AND (sqlc.arg(folder_slug)::text = '' OR f.slug = sqlc.arg(folder_slug))
              AND (NOT sqlc.arg(presets_only)::boolean OR fi.is_preset)
        )
      )
ORDER BY sk.created_at DESC;

-- name: DeleteSkill :one
-- Remove a skill (versions + folder memberships cascade). RETURNING detects an
-- RLS-invisible / absent row as a no-rows miss (→ ErrNotFound).
DELETE FROM app.skills
WHERE id = $1 AND org_id = $2
RETURNING id;

-- name: SetSkillMeta :one
-- Fill a skill's human metadata (from SKILL.md frontmatter on finalize, or an
-- explicit edit). Empty strings are passed as NULL so "unset" round-trips.
UPDATE app.skills
SET title = $2,
    description = $3
WHERE id = $1 AND org_id = $4
RETURNING id, org_id, slug, owner_user_id, title, description, current_version_id, feed_visible, created_at, allow_member_edits;

-- name: SetSkillFeedVisible :one
-- Share a skill to the org feed (true) or make it private/off-feed (false). RLS
-- scopes the UPDATE to the active org; the handler restricts it to the skill's
-- owner or an org admin/owner. A miss surfaces as a no-rows error (→ ErrNotFound).
UPDATE app.skills
SET feed_visible = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, slug, owner_user_id, title, description, current_version_id, feed_visible, created_at, allow_member_edits;

-- name: SetSkillCurrentVersion :exec
-- Flip the live pointer (finalize = publish in the latest-only v1 model).
UPDATE app.skills
SET current_version_id = $2
WHERE id = $1 AND org_id = $3;

-- name: NextSkillVersionNo :one
SELECT COALESCE(MAX(version_no), 0) + 1 AS next_version_no
FROM app.skill_versions
WHERE skill_id = $1 AND org_id = $2;

-- name: CreateSkillVersion :one
INSERT INTO app.skill_versions (
    org_id, skill_id, version_no, status, content_hash, size_bytes, created_by
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, org_id, skill_id, version_no, status, content_hash, size_bytes, created_by, created_at;

-- name: UpsertSkillVersion :one
-- Get-or-create a version by its (skill_id, content_hash): a no-op DO UPDATE so
-- RETURNING always yields the row whether it was just inserted or already
-- existed. Used by idempotent seeding so a retried seed can't raise 23505 and
-- abort the transaction. The no-op update sets status to itself.
INSERT INTO app.skill_versions (
    org_id, skill_id, version_no, status, content_hash, size_bytes, created_by
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (skill_id, content_hash) DO UPDATE
SET status = app.skill_versions.status
RETURNING id, org_id, skill_id, version_no, status, content_hash, size_bytes, created_by, created_at;

-- name: GetSkillVersion :one
SELECT id, org_id, skill_id, version_no, status, content_hash, size_bytes, created_by, created_at
FROM app.skill_versions
WHERE id = $1 AND org_id = $2;

-- name: GetSkillVersionByContentHash :one
-- Idempotent re-upload of identical content (the per-skill content_hash unique
-- constraint backs this).
SELECT id, org_id, skill_id, version_no, status, content_hash, size_bytes, created_by, created_at
FROM app.skill_versions
WHERE skill_id = $1 AND content_hash = $2 AND org_id = $3;

-- ===========================================================================
-- skill folders — admin-curated taxonomy + preset flags
-- ===========================================================================

-- name: CreateSkillFolder :one
INSERT INTO app.skill_folders (org_id, slug, title)
VALUES ($1, $2, $3)
RETURNING id, org_id, slug, title, created_at;

-- name: GetOrCreateSkillFolder :one
-- Get-or-create a folder by (org_id, slug): a no-op DO UPDATE so RETURNING
-- always yields the row. Used by idempotent seeding so re-running against an
-- org that already has a default folder (e.g. an admin created it first) never
-- raises 23505 and aborts the seed transaction.
INSERT INTO app.skill_folders (org_id, slug, title)
VALUES ($1, $2, $3)
ON CONFLICT (org_id, slug) DO UPDATE
SET title = app.skill_folders.title
RETURNING id, org_id, slug, title, created_at;

-- name: GetSkillFolder :one
SELECT id, org_id, slug, title, created_at
FROM app.skill_folders
WHERE id = $1 AND org_id = $2;

-- name: GetSkillFolderBySlug :one
SELECT id, org_id, slug, title, created_at
FROM app.skill_folders
WHERE slug = $1 AND org_id = $2;

-- name: ListSkillFolders :many
-- The org's folders with their member counts (the folder tabs + admin panel).
SELECT
    f.id, f.org_id, f.slug, f.title, f.created_at,
    COALESCE((SELECT COUNT(*) FROM app.skill_folder_items fi WHERE fi.folder_id = f.id), 0)::bigint AS item_count
FROM app.skill_folders f
WHERE f.org_id = $1
ORDER BY f.slug;

-- name: RenameSkillFolder :one
UPDATE app.skill_folders
SET title = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, slug, title, created_at;

-- name: DeleteSkillFolder :one
-- Memberships cascade; the skills themselves survive.
DELETE FROM app.skill_folders
WHERE id = $1 AND org_id = $2
RETURNING id;

-- name: LockSkillFolderQuota :exec
-- Serialize concurrent membership inserts for the SAME folder, so the COUNT →
-- per-folder cap check → INSERT is a critical section (free tier caps skills per
-- folder; see quota.ResourceSkillPerFolder).
SELECT pg_advisory_xact_lock(hashtext($1::text || ':folder_items'));

-- name: CountFolderItems :one
SELECT count(*)::bigint AS n
FROM app.skill_folder_items
WHERE folder_id = $1 AND org_id = $2;

-- name: UpsertSkillFolderItem :exec
-- Add a skill to a folder (or update its preset flag if already a member).
INSERT INTO app.skill_folder_items (org_id, folder_id, skill_id, is_preset, added_by)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (folder_id, skill_id) DO UPDATE
SET is_preset = EXCLUDED.is_preset
WHERE app.skill_folder_items.org_id = EXCLUDED.org_id;

-- name: RemoveSkillFolderItem :one
DELETE FROM app.skill_folder_items
WHERE folder_id = $1 AND skill_id = $2 AND org_id = $3
RETURNING skill_id;

-- name: SetSkillFolderItemPreset :one
UPDATE app.skill_folder_items
SET is_preset = $3
WHERE folder_id = $1 AND skill_id = $2 AND org_id = $4
RETURNING folder_id, skill_id, is_preset;

-- name: ListFoldersForSkills :many
-- Folder memberships for a set of skills in one round-trip (the folder chips on
-- each row of a skills listing — no N+1).
SELECT fi.skill_id, f.id AS folder_id, f.slug, f.title, fi.is_preset
FROM app.skill_folder_items fi
JOIN app.skill_folders f ON f.id = fi.folder_id
WHERE fi.skill_id = ANY(sqlc.arg(skill_ids)::uuid[])
  AND fi.org_id = sqlc.arg(org_id) AND f.org_id = sqlc.arg(org_id)
ORDER BY f.slug;

-- name: ListFolderSkills :many
-- Every skill in a folder that has a live version (the bulk-download set).
SELECT sqlc.embed(sk),
       COALESCE(v.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(v.version_no, 0)::int AS version
FROM app.skill_folder_items fi
JOIN app.skills sk ON sk.id = fi.skill_id
LEFT JOIN app.skill_versions v ON v.id = sk.current_version_id
WHERE fi.folder_id = $1
  AND fi.org_id = $2 AND sk.org_id = $2
  AND sk.current_version_id IS NOT NULL
ORDER BY sk.slug;

-- name: DeleteSkillFolderItemsForSkill :exec
-- Replace-memberships helper: clear a skill's memberships before re-inserting
-- the new set (PUT /skills/{id}/folders semantics), preserving nothing.
DELETE FROM app.skill_folder_items
WHERE skill_id = $1 AND org_id = $2;

-- ===========================================================================
-- skills seeding — lazy per-org default folders + preset skills
-- ===========================================================================

-- name: ListCurrentSkillVersionsForGC :many
-- Every skill's CURRENT version (latest-only model: that is the only version
-- whose blobs must survive GC — superseded skill versions' blobs become
-- orphans). The R2 GC unions these manifests' blob refs with the retained site
-- versions' refs before deleting unreferenced org blobs; without this, skill
-- content would look orphaned to a site-only GC and be deleted. RLS scopes the
-- rows to the active org.
SELECT sk.id AS skill_id, sk.current_version_id AS version_id
FROM app.skills sk
WHERE sk.current_version_id IS NOT NULL AND sk.org_id = $1
ORDER BY sk.id;

-- name: LockOrgSkillsSeed :exec
-- Serialize concurrent first-touches of the skills feature for an org, so the
-- skills_seeded check → seed → set-flag sequence runs exactly once.
SELECT pg_advisory_xact_lock(hashtext($1::text || ':skills_seed'));

-- name: GetOrgSkillsSeeded :one
SELECT COALESCE(
    (SELECT skills_seeded FROM app.org_meta WHERE id = $1),
    false
)::boolean AS skills_seeded;

-- name: SetOrgSkillsSeeded :exec
UPDATE app.org_meta
SET skills_seeded = $2
WHERE id = $1;

-- ===========================================================================
-- preview routes — time-limited draft hosts pinned to one version
-- ===========================================================================

-- name: UpsertPreviewRoute :exec
-- Register (or renew) a preview host pinned to a specific draft version. PK on
-- host enforces global uniqueness like every other route; ON CONFLICT updates
-- only a row this org already owns AND that is a preview for the same site (a
-- canonical/custom route can never be silently downgraded to a preview).
INSERT INTO app.host_routes (host, org_id, site_id, kind, version_id, expires_at)
VALUES ($1, $2, $3, 'preview', $4, $5)
ON CONFLICT (host) DO UPDATE
SET version_id = EXCLUDED.version_id,
    expires_at = EXCLUDED.expires_at
WHERE app.host_routes.org_id = EXCLUDED.org_id
  AND app.host_routes.site_id = EXCLUDED.site_id
  AND app.host_routes.kind = 'preview';

-- name: SetVersionPreviewExpiry :exec
-- Mirror of the preview route's deadline on the version row (NULL = no active
-- preview); the draft-aware GC and the dashboard's "preview expired" state read
-- this without joining host_routes.
UPDATE app.site_versions
SET preview_expires_at = $2
WHERE id = $1 AND org_id = $3;

-- name: ListPreviewRoutesForVersion :many
SELECT host, org_id, site_id, created_at, kind, version_id, expires_at
FROM app.host_routes
WHERE version_id = $1 AND kind = 'preview' AND org_id = $2
ORDER BY host;

-- name: DeletePreviewRoutesForVersion :many
-- Drop a version's preview routes, returning the hosts so the caller can also
-- delete the KV keys (publish and explicit preview deletion).
DELETE FROM app.host_routes
WHERE version_id = $1 AND kind = 'preview' AND org_id = $2
RETURNING host;

-- name: DeleteSitePreviewRoutesExcept :many
-- Drop a site's preview routes except the one pinning keep_version_id, returning
-- the removed hosts for KV cleanup. Keeps at most one live preview per site.
-- Pass NULL for keep_version_id to remove ALL of the site's previews (publish).
DELETE FROM app.host_routes
WHERE site_id = sqlc.arg('site_id')
  AND org_id = sqlc.arg('org_id')
  AND kind = 'preview'
  AND version_id IS DISTINCT FROM sqlc.narg('keep_version_id')
RETURNING host;

-- name: ListPreviewRoutesForRebuild :many
-- Unexpired preview routes joined to their site's access fields, for the DR
-- rebuild: previews are part of the "KV is rebuildable from Postgres"
-- invariant. Expired rows are skipped (the edge would 410 them anyway).
SELECT
    hr.host       AS host,
    s.id          AS site_id,
    s.org_id      AS org_id,
    s.slug        AS slug,
    s.access_mode AS access_mode,
    hr.version_id AS version_id,
    hr.expires_at AS expires_at
FROM app.host_routes hr
JOIN app.sites s ON s.id = hr.site_id
WHERE hr.kind = 'preview'
  AND hr.org_id = $1 AND s.org_id = $1
  AND hr.version_id IS NOT NULL
  AND hr.expires_at > now()
ORDER BY hr.host;

-- name: DeleteExpiredPreviewRoutes :many
-- Ops sweep: purge preview rows whose deadline passed more than the supplied
-- grace interval ago, returning hosts for KV cleanup. The edge already 410s
-- them; this is bookkeeping, not enforcement.
DELETE FROM app.host_routes
WHERE kind = 'preview' AND expires_at < $1 AND org_id = $2
RETURNING host;

-- ===========================================================================
-- chat logs (Share This Session) — append-only conversation histories with
-- optional site attachment (migration 0013)
-- ===========================================================================

-- name: LockOrgChatLogQuota :exec
-- Serialize concurrent chat-log creates for the SAME org (the same COUNT →
-- policy → INSERT critical section the site/skill caps use).
SELECT pg_advisory_xact_lock(hashtext($1::text || ':chat_logs'));

-- name: LockChatLogAppend :exec
-- Serialize appends/prunes/deletes on ONE log: the append tx holds this across
-- COUNT → policy (hard cap) or INSERT → prune (window), so two concurrent
-- appends can't both slip past the cap or over-prune.
SELECT pg_advisory_xact_lock(hashtext($1::text || ':chat_append'));

-- name: CountChatLogsForOrg :one
SELECT count(*)::bigint AS n
FROM app.chat_logs
WHERE org_id = $1;

-- name: CreateChatLog :one
INSERT INTO app.chat_logs (org_id, site_id, title, source_tool, created_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, org_id, site_id, title, source_tool, panel_enabled, next_seq, created_by, created_at, allow_member_edits;

-- name: GetChatLog :one
SELECT id, org_id, site_id, title, source_tool, panel_enabled, next_seq, created_by, created_at, allow_member_edits
FROM app.chat_logs
WHERE id = $1 AND org_id = $2;

-- name: GetChatLogBySite :one
SELECT id, org_id, site_id, title, source_tool, panel_enabled, next_seq, created_by, created_at, allow_member_edits
FROM app.chat_logs
WHERE site_id = $1 AND org_id = $2;

-- name: ListChatLogs :many
-- The org's chat library, newest first, with a live message count per log.
SELECT cl.id, cl.org_id, cl.site_id, cl.title, cl.source_tool, cl.panel_enabled,
       cl.next_seq, cl.created_by, cl.created_at, cl.allow_member_edits,
       (SELECT count(*) FROM app.chat_messages m WHERE m.chat_log_id = cl.id)::bigint AS message_count
FROM app.chat_logs cl
WHERE cl.org_id = $1
ORDER BY cl.created_at DESC;

-- name: SetChatLogSite :one
-- Attach ($2 = site id), detach ($2 = NULL), or move a log. The partial unique
-- index chat_logs_site_key rejects attaching to a site that already has one.
UPDATE app.chat_logs
SET site_id = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, site_id, title, source_tool, panel_enabled, next_seq, created_by, created_at, allow_member_edits;

-- name: SetChatLogPanelEnabled :one
UPDATE app.chat_logs
SET panel_enabled = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, site_id, title, source_tool, panel_enabled, next_seq, created_by, created_at, allow_member_edits;

-- name: DeleteChatLog :execrows
DELETE FROM app.chat_logs WHERE id = $1 AND org_id = $2;

-- name: CountChatMessages :one
SELECT count(*)::bigint AS n
FROM app.chat_messages
WHERE chat_log_id = $1 AND org_id = $2;

-- name: AllocateChatSeq :one
-- Reserve $2 consecutive seq numbers; returns the FIRST reserved number. seq
-- stays monotonic across pruning because the allocator never rewinds.
UPDATE app.chat_logs
SET next_seq = next_seq + $2::int
WHERE id = $1 AND org_id = $3
RETURNING (next_seq - $2::int)::int AS base_seq;

-- name: InsertChatMessage :one
INSERT INTO app.chat_messages (org_id, chat_log_id, seq, version_id, created_by, role, kind, content, meta)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id, org_id, chat_log_id, seq, version_id, created_by, role, kind, content, meta, created_at;

-- name: ListChatMessages :many
-- Ascending seq page: seq > $2, LIMIT $3 (the panel and API both page forward).
SELECT id, org_id, chat_log_id, seq, version_id, created_by, role, kind, content, meta, created_at
FROM app.chat_messages
WHERE chat_log_id = $1 AND seq > $2 AND org_id = $4
ORDER BY seq ASC
LIMIT $3;

-- name: DeleteChatMessage :execrows
DELETE FROM app.chat_messages WHERE chat_log_id = $1 AND seq = $2 AND org_id = $3;

-- name: PruneChatMessages :execrows
-- Free-tier rolling window: keep the NEWEST $2 rows of the log, delete the
-- rest. Runs under LockChatLogAppend in the same tx as the INSERT.
DELETE FROM app.chat_messages m
WHERE m.chat_log_id = $1
  AND m.org_id = $3
  AND m.seq NOT IN (
      SELECT keep.seq FROM app.chat_messages keep
      WHERE keep.chat_log_id = $1 AND keep.org_id = $3
      ORDER BY keep.seq DESC
      LIMIT $2
  );

-- name: GetChatLogsEnabled :one
-- The org chat-log kill switch; fail-soft true (like GetPlanTier's default).
SELECT COALESCE(
    (SELECT chat_logs_enabled FROM app.org_meta WHERE id = $1),
    true
)::boolean AS chat_logs_enabled;

-- name: SetChatLogsEnabled :exec
UPDATE app.org_meta
SET chat_logs_enabled = $2
WHERE id = $1;

-- name: GetSiteCurrentVersionID :one
-- The version stamp for an append while attached (NULL before first publish).
SELECT current_version_id
FROM app.sites
WHERE id = $1 AND org_id = $2;

-- ===========================================================================
-- collaboration toggles (migration 0014): "allow non-creators to modify"
-- ===========================================================================

-- name: SetSiteAllowMemberEdits :one
UPDATE app.sites
SET allow_member_edits = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind;

-- name: SetSkillAllowMemberEdits :one
UPDATE app.skills
SET allow_member_edits = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, slug, owner_user_id, title, description, current_version_id, feed_visible, created_at, allow_member_edits;

-- name: SetChatLogAllowMemberEdits :one
UPDATE app.chat_logs
SET allow_member_edits = $2
WHERE id = $1 AND org_id = $3
RETURNING id, org_id, site_id, title, source_tool, panel_enabled, next_seq, created_by, created_at, allow_member_edits;

-- ===========================================================================
-- API keys (migration 0016): org-scoped credentials for the SDK / CLI / CI.
-- The auth-boundary lookup is app.resolve_api_key() (SECURITY DEFINER, called via
-- raw pgx since sqlc can't type a RETURNS TABLE function); the management queries
-- below run under the caller's RLS tenant context.
-- ===========================================================================

-- name: CreateAPIKey :one
-- Mint a key for the active org. key_hash is the sha256 of the full secret (which
-- the caller has already discarded after returning it once); key_prefix is the
-- non-secret display handle. Never returns key_hash.
INSERT INTO app.api_keys (org_id, created_by, name, key_hash, key_prefix, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, org_id, created_by, name, key_prefix, scopes, site_id, last_used_at, expires_at, created_at, revoked_at, revoked_by;

-- name: ListAPIKeys :many
-- The active org's keys, newest first (RLS-scoped; backed by api_keys_org_idx).
-- Metadata + prefix only — never the hash, never the secret.
SELECT id, org_id, created_by, name, key_prefix, scopes, site_id, last_used_at, expires_at, created_at, revoked_at, revoked_by
FROM app.api_keys
WHERE org_id = $1
ORDER BY created_at DESC;

-- name: GetAPIKey :one
-- One key by id in the active org (RLS-scoped).
SELECT id, org_id, created_by, name, key_prefix, scopes, site_id, last_used_at, expires_at, created_at, revoked_at, revoked_by
FROM app.api_keys
WHERE id = $1 AND org_id = $2;

-- name: RevokeAPIKey :one
-- Revoke a key that is still LIVE (revoked_at IS NULL). Matching only unrevoked
-- rows makes revocation a genuine transition: 1 row → the key went live→revoked
-- (the caller writes the audit event); 0 rows → the key is absent OR already
-- revoked, which the caller disambiguates with GetAPIKey (already-revoked is an
-- idempotent no-op, no duplicate audit row).
UPDATE app.api_keys
SET revoked_at = now(), revoked_by = $3
WHERE id = $1 AND org_id = $2 AND revoked_at IS NULL
RETURNING id, org_id, created_by, name, key_prefix, scopes, site_id, last_used_at, expires_at, created_at, revoked_at, revoked_by;

-- name: TouchAPIKeyLastUsed :exec
-- Best-effort, throttled last-used stamp: update at most once per 5 minutes per key
-- so a keyed GET doesn't become a write on every request. Runs under the resolved
-- org's tenant context (RLS-scoped by org_id).
UPDATE app.api_keys
SET last_used_at = now()
WHERE id = $1 AND org_id = $2
  AND (last_used_at IS NULL OR last_used_at < now() - interval '5 minutes');

-- ===========================================================================
-- org memory — durable per-org facts + extraction watermarks + content chunks
-- (migration 0017). Embeddings travel as text ('[f1,f2,...]') behind ::vector
-- casts; the API never scans them back.
-- ===========================================================================

-- name: LockOrgMemoryQuota :exec
-- Serialize concurrent memory creates for the SAME org (the same COUNT →
-- policy → INSERT critical section the site/skill/chat caps use).
SELECT pg_advisory_xact_lock(hashtext($1::text || ':org_memories'));

-- name: CountOrgMemories :one
SELECT COUNT(*) FROM app.org_memories
WHERE org_id = $1;

-- name: UpsertOrgMemory :one
-- Insert a memory, or — when the same normalized content already exists for
-- the org — refresh its updated_at/source instead. Never resurrects a
-- disabled row (the flag survives the upsert). `inserted` distinguishes a
-- genuinely new fact from a refresh (xmax = 0 only on freshly inserted rows).
INSERT INTO app.org_memories (org_id, kind, content, content_hash, embedding, embedding_model, source_kind, source_id, source_tool, created_by)
VALUES ($1, $2, $3, $4, NULLIF($5::text, '')::vector, $6, $7, $8, $9, $10)
ON CONFLICT (org_id, content_hash) DO UPDATE
SET updated_at = now(), source_kind = EXCLUDED.source_kind, source_id = EXCLUDED.source_id
RETURNING id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at, (xmax = 0) AS inserted;

-- name: GetOrgMemory :one
SELECT id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at
FROM app.org_memories
WHERE id = $1 AND org_id = $2;

-- name: ListOrgMemories :many
-- Filterable list for the dashboard/CLI: empty kind/query match everything;
-- pinned_only/include_disabled narrow or widen. Pinned rows sort first.
SELECT id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at
FROM app.org_memories
WHERE org_id = $1
  AND ($2::text = '' OR kind = $2::text)
  AND ($3::text = '' OR content ILIKE '%' || $3::text || '%')
  AND (NOT $4::boolean OR pinned)
  AND ($5::boolean OR NOT disabled)
ORDER BY pinned DESC, updated_at DESC
LIMIT $6 OFFSET $7;

-- name: ListPinnedOrgMemories :many
-- The always-injected set (pinned, not disabled), newest first.
SELECT id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at
FROM app.org_memories
WHERE org_id = $1 AND pinned AND NOT disabled
ORDER BY updated_at DESC
LIMIT $2;

-- name: SearchOrgMemories :many
-- Cosine ANN over the org's enabled, embedded rows produced by the active
-- embedding model. Pinned rows are excluded here (fetched separately, always
-- included) so the k budget goes to genuinely retrieved memories.
SELECT id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at,
       (embedding <=> $2::vector)::float8 AS distance
FROM app.org_memories
WHERE org_id = $1 AND NOT disabled AND NOT pinned
  AND embedding IS NOT NULL AND embedding_model = $3
ORDER BY embedding <=> $2::vector
LIMIT $4;

-- name: UpdateOrgMemoryContent :one
-- Admin edit: new content implies a new hash + embedding (the caller
-- re-embeds before calling).
UPDATE app.org_memories
SET content = $3, content_hash = $4, embedding = NULLIF($5::text, '')::vector, embedding_model = $6, kind = $7, updated_at = now()
WHERE id = $1 AND org_id = $2
RETURNING id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at;

-- name: SetOrgMemoryPinned :one
UPDATE app.org_memories
SET pinned = $3, updated_at = now()
WHERE id = $1 AND org_id = $2
RETURNING id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at;

-- name: SetOrgMemoryDisabled :one
UPDATE app.org_memories
SET disabled = $3, updated_at = now()
WHERE id = $1 AND org_id = $2
RETURNING id, org_id, kind, content, content_hash, embedding_model, source_kind, source_id, source_tool, pinned, disabled, created_by, created_at, updated_at, last_used_at;

-- name: DeleteOrgMemory :execrows
DELETE FROM app.org_memories
WHERE id = $1 AND org_id = $2;

-- name: TouchOrgMemoriesUsed :exec
-- Best-effort retrieval stamp for the dashboard's "last used" column.
UPDATE app.org_memories
SET last_used_at = now()
WHERE org_id = $1 AND id = ANY($2::uuid[]);

-- name: GetMemoryEnabled :one
SELECT memory_enabled FROM app.org_meta WHERE id = $1;

-- name: SetMemoryEnabled :exec
-- Org-level memory kill switch (owner/admin only, enforced in Go).
UPDATE app.org_meta
SET memory_enabled = $2
WHERE id = $1;

-- name: GetMemoryIngest :one
SELECT org_id, source_kind, source_id, through_seq, updated_at
FROM app.org_memory_ingests
WHERE org_id = $1 AND source_kind = $2 AND source_id = $3;

-- name: UpsertMemoryIngest :exec
-- Advance an extraction watermark. GREATEST keeps it monotonic under races.
INSERT INTO app.org_memory_ingests (org_id, source_kind, source_id, through_seq)
VALUES ($1, $2, $3, $4)
ON CONFLICT (org_id, source_kind, source_id) DO UPDATE
SET through_seq = GREATEST(app.org_memory_ingests.through_seq, EXCLUDED.through_seq), updated_at = now();

-- name: DeleteContentChunksForVersion :execrows
DELETE FROM app.org_content_chunks
WHERE org_id = $1 AND version_id = $2;

-- name: DeleteContentChunksForSkill :execrows
DELETE FROM app.org_content_chunks
WHERE org_id = $1 AND skill_id = $2;

-- name: InsertContentChunk :exec
INSERT INTO app.org_content_chunks (org_id, source_kind, version_id, site_id, skill_id, path, chunk_seq, content, embedding, embedding_model)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9::text, '')::vector, $10)
ON CONFLICT DO NOTHING;

-- name: SearchContentChunks :many
-- Cosine ANN over the org's content chunks, labeled with the owning site or
-- skill slug so retrieval output can say where a passage came from. Site
-- chunks are limited to each site's CURRENT version (stale drafts and old
-- publishes don't pollute retrieval).
SELECT c.id, c.source_kind, c.path, c.chunk_seq, c.content,
       s.slug AS site_slug, sk.slug AS skill_slug,
       (c.embedding <=> $2::vector)::float8 AS distance
FROM app.org_content_chunks c
LEFT JOIN app.sites s ON s.id = c.site_id
LEFT JOIN app.skills sk ON sk.id = c.skill_id
WHERE c.org_id = $1 AND c.embedding IS NOT NULL AND c.embedding_model = $3
  AND (c.source_kind <> 'site_version' OR s.current_version_id = c.version_id)
ORDER BY c.embedding <=> $2::vector
LIMIT $4;

-- name: GetOrgMemoryByHash :one
-- The quota check's refresh probe: at cap, an upsert may still refresh an
-- existing row (same hash) but must not insert a new one.
SELECT id FROM app.org_memories
WHERE org_id = $1 AND content_hash = $2;

-- name: NearestOrgMemory :one
-- The extraction dedupe probe: nearest neighbor over ALL rows — pinned and
-- disabled INCLUDED (unlike SearchOrgMemories) — so a reworded restatement of
-- a pinned fact can't duplicate it and a disabled fact can't sneak back in
-- under new wording.
SELECT id, (embedding <=> $2::vector)::float8 AS distance
FROM app.org_memories
WHERE org_id = $1 AND embedding IS NOT NULL AND embedding_model = $3
ORDER BY embedding <=> $2::vector
LIMIT 1;

-- ===========================================================================
-- project rooms (migration 0019)
-- Membership is filtered in every query. RLS remains the org backstop.
-- ===========================================================================

-- name: GetProjectRoomsEnabled :one
SELECT project_rooms_enabled FROM app.org_meta WHERE id = sqlc.arg(org_id);

-- name: SetProjectRoomsEnabled :one
UPDATE app.org_meta
SET project_rooms_enabled = sqlc.arg(enabled)
WHERE id = sqlc.arg(org_id)
RETURNING project_rooms_enabled;

-- name: CountProjectRoomsForOrg :one
SELECT count(*)::bigint AS count FROM app.project_rooms WHERE org_id = sqlc.arg(org_id);

-- name: InsertProjectRoom :one
INSERT INTO app.project_rooms (org_id, name, owner_user_id)
VALUES (sqlc.arg(org_id), sqlc.arg(name), sqlc.arg(owner_user_id))
RETURNING id, org_id, name, owner_user_id, created_at, updated_at;

-- name: InsertProjectRoomMember :one
INSERT INTO app.project_room_members (org_id, room_id, user_id, role)
VALUES (sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(user_id), sqlc.arg(role))
RETURNING org_id, room_id, user_id, role, created_at, updated_at;

-- name: GetProjectRoomMember :one
SELECT org_id, room_id, user_id, role, created_at, updated_at
FROM app.project_room_members
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id) AND user_id = sqlc.arg(user_id);

-- name: ListProjectRoomsForMember :many
SELECT r.id, r.org_id, r.name, r.owner_user_id, r.created_at, r.updated_at, m.role
FROM app.project_rooms r
JOIN app.project_room_members m
  ON m.room_id = r.id AND m.org_id = r.org_id AND m.user_id = sqlc.arg(user_id)
WHERE r.org_id = sqlc.arg(org_id)
ORDER BY r.created_at DESC;

-- name: ListProjectRoomMembers :many
SELECT org_id, room_id, user_id, role, created_at, updated_at
FROM app.project_room_members
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
ORDER BY created_at;

-- name: CountProjectRoomMembers :one
SELECT count(*)::bigint AS count
FROM app.project_room_members
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id);

-- name: UpdateProjectRoomName :one
UPDATE app.project_rooms
SET name = sqlc.arg(name), updated_at = now()
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id)
RETURNING id, org_id, name, owner_user_id, created_at, updated_at;

-- name: UpdateProjectRoomOwner :exec
UPDATE app.project_rooms
SET owner_user_id = sqlc.arg(owner_user_id), updated_at = now()
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id);

-- name: DeleteProjectRoom :execrows
DELETE FROM app.project_rooms
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id);

-- name: UpdateProjectRoomMemberRole :one
UPDATE app.project_room_members
SET role = sqlc.arg(role), updated_at = now()
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id) AND user_id = sqlc.arg(user_id)
RETURNING org_id, room_id, user_id, role, created_at, updated_at;

-- name: DeleteProjectRoomMember :execrows
DELETE FROM app.project_room_members
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id) AND user_id = sqlc.arg(user_id);

-- name: TransferProjectRoomOwner :execrows
UPDATE app.project_room_members
SET role = CASE WHEN user_id = sqlc.arg(new_owner) THEN 'owner' ELSE 'editor' END,
    updated_at = now()
WHERE org_id = sqlc.arg(org_id)
  AND room_id = sqlc.arg(room_id)
  AND user_id IN (sqlc.arg(old_owner), sqlc.arg(new_owner));

-- name: InsertProjectRoomSite :one
INSERT INTO app.project_room_sites (org_id, room_id, site_id, created_by)
VALUES (sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(site_id), sqlc.arg(created_by))
RETURNING org_id, room_id, site_id, created_by, created_at;

-- name: DeleteProjectRoomSite :execrows
DELETE FROM app.project_room_sites
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id) AND site_id = sqlc.arg(site_id);

-- name: ListProjectRoomSites :many
SELECT org_id, room_id, site_id, created_by, created_at
FROM app.project_room_sites
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
ORDER BY created_at;

-- name: GetProjectRoomSite :one
SELECT org_id, room_id, site_id, created_by, created_at
FROM app.project_room_sites
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id) AND site_id = sqlc.arg(site_id);

-- name: InsertReviewThread :one
INSERT INTO app.review_threads (
    org_id, room_id, site_id, version_id, content_hash, page, anchor_kind, anchor, created_by
) VALUES (
    sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(site_id), sqlc.arg(version_id),
    sqlc.arg(content_hash), sqlc.arg(page), sqlc.arg(anchor_kind), sqlc.arg(anchor),
    sqlc.arg(created_by)
)
RETURNING id, org_id, room_id, site_id, version_id, content_hash, page, anchor_kind, anchor,
          anchor_state, status, created_by, created_at, resolved_by, resolved_at;

-- name: GetReviewThreadForMember :one
SELECT t.id, t.org_id, t.room_id, t.site_id, t.version_id, t.content_hash, t.page,
       t.anchor_kind, t.anchor, t.anchor_state, t.status, t.created_by, t.created_at,
       t.resolved_by, t.resolved_at, m.role
FROM app.review_threads t
JOIN app.project_room_members m
  ON m.room_id = t.room_id AND m.org_id = t.org_id AND m.user_id = sqlc.arg(user_id)
WHERE t.id = sqlc.arg(id) AND t.org_id = sqlc.arg(org_id) AND t.room_id = sqlc.arg(room_id);

-- name: ListReviewThreadsForMember :many
SELECT t.id, t.org_id, t.room_id, t.site_id, t.version_id, t.content_hash, t.page,
       t.anchor_kind, t.anchor, t.anchor_state, t.status, t.created_by, t.created_at,
       t.resolved_by, t.resolved_at
FROM app.review_threads t
JOIN app.project_room_members m
  ON m.room_id = t.room_id AND m.org_id = t.org_id AND m.user_id = sqlc.arg(user_id)
WHERE t.org_id = sqlc.arg(org_id)
  AND t.room_id = sqlc.arg(room_id)
  AND (sqlc.narg(site_id)::uuid IS NULL OR t.site_id = sqlc.narg(site_id)::uuid)
  AND (sqlc.narg(version_id)::uuid IS NULL OR t.version_id = sqlc.narg(version_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR t.status = sqlc.narg(status)::text)
ORDER BY t.created_at ASC
LIMIT sqlc.arg(lim);

-- name: UpdateReviewThreadAnchor :one
UPDATE app.review_threads
SET anchor_kind = sqlc.arg(anchor_kind),
    anchor = sqlc.arg(anchor),
    anchor_state = sqlc.arg(anchor_state)
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
RETURNING id, org_id, room_id, site_id, version_id, content_hash, page, anchor_kind, anchor,
          anchor_state, status, created_by, created_at, resolved_by, resolved_at;

-- name: UpdateReviewThreadStatus :one
UPDATE app.review_threads
SET status = sqlc.arg(status),
    resolved_by = sqlc.narg(resolved_by),
    resolved_at = CASE WHEN sqlc.arg(status) = 'resolved' THEN now() ELSE NULL END
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
RETURNING id, org_id, room_id, site_id, version_id, content_hash, page, anchor_kind, anchor,
          anchor_state, status, created_by, created_at, resolved_by, resolved_at;

-- name: InsertReviewAnchorRevision :one
INSERT INTO app.review_anchor_revisions (
    org_id, thread_id, anchor_kind, anchor, page, anchor_state, reason, actor_user_id
) VALUES (
    sqlc.arg(org_id), sqlc.arg(thread_id), sqlc.arg(anchor_kind), sqlc.arg(anchor),
    sqlc.arg(page), sqlc.arg(anchor_state), sqlc.arg(reason), sqlc.arg(actor_user_id)
)
RETURNING id, org_id, thread_id, anchor_kind, anchor, page, anchor_state, reason, actor_user_id, created_at;

-- name: ListReviewAnchorRevisions :many
SELECT id, org_id, thread_id, anchor_kind, anchor, page, anchor_state, reason, actor_user_id, created_at
FROM app.review_anchor_revisions
WHERE org_id = sqlc.arg(org_id) AND thread_id = sqlc.arg(thread_id)
ORDER BY created_at ASC;

-- name: InsertReviewReply :one
INSERT INTO app.review_replies (org_id, thread_id, author_user_id, body)
VALUES (sqlc.arg(org_id), sqlc.arg(thread_id), sqlc.arg(author_user_id), sqlc.arg(body))
RETURNING id, org_id, thread_id, author_user_id, body, created_at;

-- name: ListReviewReplies :many
SELECT id, org_id, thread_id, author_user_id, body, created_at
FROM app.review_replies
WHERE org_id = sqlc.arg(org_id) AND thread_id = sqlc.arg(thread_id)
ORDER BY created_at ASC;

-- name: InsertReviewApproval :one
INSERT INTO app.review_version_approvals (
    org_id, room_id, site_id, version_id, content_hash, user_id
) VALUES (
    sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(site_id), sqlc.arg(version_id),
    sqlc.arg(content_hash), sqlc.arg(user_id)
)
ON CONFLICT (room_id, version_id, user_id) DO NOTHING
RETURNING org_id, room_id, site_id, version_id, content_hash, user_id, created_at;

-- name: GetReviewApproval :one
SELECT org_id, room_id, site_id, version_id, content_hash, user_id, created_at
FROM app.review_version_approvals
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
  AND version_id = sqlc.arg(version_id) AND user_id = sqlc.arg(user_id);

-- name: DeleteReviewApproval :execrows
DELETE FROM app.review_version_approvals
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
  AND version_id = sqlc.arg(version_id) AND user_id = sqlc.arg(user_id);

-- name: ListReviewApprovals :many
SELECT org_id, room_id, site_id, version_id, content_hash, user_id, created_at
FROM app.review_version_approvals
WHERE org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id)
  AND (sqlc.narg(version_id)::uuid IS NULL OR version_id = sqlc.narg(version_id)::uuid)
ORDER BY created_at;

-- name: UpsertReviewRead :one
INSERT INTO app.review_read_state (org_id, room_id, user_id, last_read_at)
VALUES (sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(user_id), now())
ON CONFLICT (room_id, user_id) DO UPDATE SET last_read_at = now()
RETURNING org_id, room_id, user_id, last_read_at;

-- name: InsertReviewActivity :one
INSERT INTO app.review_activity (
    org_id, room_id, actor_user_id, kind, thread_id, site_id, version_id
) VALUES (
    sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(actor_user_id), sqlc.arg(kind),
    sqlc.narg(thread_id), sqlc.narg(site_id), sqlc.narg(version_id)
)
RETURNING id, org_id, room_id, actor_user_id, kind, thread_id, site_id, version_id, created_at;

-- name: ListReviewActivity :many
SELECT a.id, a.org_id, a.room_id, a.actor_user_id, a.kind, a.thread_id, a.site_id, a.version_id, a.created_at
FROM app.review_activity a
JOIN app.project_room_members m
  ON m.room_id = a.room_id AND m.org_id = a.org_id AND m.user_id = sqlc.arg(user_id)
WHERE a.org_id = sqlc.arg(org_id)
  AND a.room_id = sqlc.arg(room_id)
  AND (a.site_id IS NULL OR EXISTS (
    SELECT 1 FROM app.project_room_sites rs
    JOIN app.sites site ON site.id = rs.site_id AND site.org_id = rs.org_id
    WHERE rs.org_id = a.org_id AND rs.room_id = a.room_id AND rs.site_id = a.site_id
  ))
  AND (a.created_at, a.id) < (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_id)::uuid)
  AND a.created_at <= sqlc.arg(watermark)::timestamptz
ORDER BY a.created_at DESC, a.id DESC
LIMIT sqlc.arg(lim);

-- name: InsertReviewCandidate :one
INSERT INTO app.review_candidates (
    org_id, room_id, site_id, base_version_id, base_content_hash, content_hash, diff_hash, summary, created_by
) VALUES (
    sqlc.arg(org_id), sqlc.arg(room_id), sqlc.arg(site_id), sqlc.arg(base_version_id),
    sqlc.arg(base_content_hash), sqlc.arg(content_hash), sqlc.arg(diff_hash), sqlc.arg(summary),
    sqlc.arg(created_by)
)
RETURNING id, org_id, room_id, site_id, base_version_id, base_content_hash, content_hash, diff_hash,
          summary, state, created_by, created_at, approved_by, approved_at, rejected_by, rejected_at;

-- name: GetReviewCandidate :one
SELECT id, org_id, room_id, site_id, base_version_id, base_content_hash, content_hash, diff_hash,
       summary, state, created_by, created_at, approved_by, approved_at, rejected_by, rejected_at
FROM app.review_candidates
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id) AND room_id = sqlc.arg(room_id);

-- name: GetReviewCandidateForMember :one
SELECT c.id, c.org_id, c.room_id, c.site_id, c.base_version_id, c.base_content_hash, c.content_hash,
       c.diff_hash, c.summary, c.state, c.created_by, c.created_at, c.approved_by, c.approved_at,
       c.rejected_by, c.rejected_at, m.role
FROM app.review_candidates c
JOIN app.project_room_members m
  ON m.room_id = c.room_id AND m.org_id = c.org_id AND m.user_id = sqlc.arg(user_id)
WHERE c.id = sqlc.arg(id) AND c.org_id = sqlc.arg(org_id) AND c.room_id = sqlc.arg(room_id);

-- name: DecideReviewCandidate :one
UPDATE app.review_candidates
SET state = sqlc.arg(state),
    approved_by = sqlc.narg(approved_by),
    approved_at = CASE WHEN sqlc.arg(state) = 'approved' THEN now() ELSE approved_at END,
    rejected_by = sqlc.narg(rejected_by),
    rejected_at = CASE WHEN sqlc.arg(state) = 'rejected' THEN now() ELSE rejected_at END
WHERE id = sqlc.arg(id)
  AND org_id = sqlc.arg(org_id)
  AND room_id = sqlc.arg(room_id)
  AND state = 'pending'
  AND content_hash = sqlc.arg(content_hash)
  AND base_version_id = sqlc.arg(base_version_id)
  AND base_content_hash = sqlc.arg(base_content_hash)
RETURNING id, org_id, room_id, site_id, base_version_id, base_content_hash, content_hash, diff_hash,
          summary, state, created_by, created_at, approved_by, approved_at, rejected_by, rejected_at;

-- name: LockOrgMeta :one
-- Share-lock the org flag before exclusively locking a site. Unrelated sites
-- proceed concurrently, while feature toggles wait for all in-flight mutations.
-- Publish, access, deletes, and room attach/detach use the same lock order.
SELECT id, project_rooms_enabled
FROM app.org_meta
WHERE id = sqlc.arg(org_id)
FOR SHARE;

-- name: LockSite :one
-- Row lock shared with candidate approval so a live-pointer publish and an
-- approval decision cannot observe a stale baseline.
SELECT id, org_id, slug, owner_user_id, access_mode, current_version_id, feed_visible, title, description, created_at, allow_member_edits, resource_kind
FROM app.sites
WHERE id = sqlc.arg(id) AND org_id = sqlc.arg(org_id)
FOR UPDATE;

-- name: LockReviewCandidateForMember :one
SELECT c.id, c.org_id, c.room_id, c.site_id, c.base_version_id, c.base_content_hash, c.content_hash,
       c.diff_hash, c.summary, c.state, c.created_by, c.created_at, c.approved_by, c.approved_at,
       c.rejected_by, c.rejected_at, m.role
FROM app.review_candidates c
JOIN app.project_room_members m
  ON m.room_id = c.room_id AND m.org_id = c.org_id AND m.user_id = sqlc.arg(user_id)
WHERE c.id = sqlc.arg(id) AND c.org_id = sqlc.arg(org_id) AND c.room_id = sqlc.arg(room_id)
FOR UPDATE OF c, m;

-- name: SiteInEnabledProjectRoom :one
SELECT EXISTS (
    SELECT 1
    FROM app.project_room_sites s
    JOIN app.org_meta m ON m.id = s.org_id
    WHERE s.org_id = sqlc.arg(org_id)
      AND s.site_id = sqlc.arg(site_id)
      AND m.project_rooms_enabled
) AS controlled;

-- name: ListLiveContentHashes :many
SELECT s.id AS site_id, v.content_hash
FROM app.sites s
JOIN app.site_versions v ON v.id = s.current_version_id AND v.org_id = s.org_id
WHERE s.org_id = sqlc.arg(org_id);

-- name: MemorySourceSite :one
SELECT site_id FROM (
    SELECT v.site_id
    FROM app.org_memories m
    JOIN app.site_versions v
      ON m.source_kind = 'site_version' AND v.id = m.source_id AND v.org_id = m.org_id
    WHERE m.id = sqlc.arg(id) AND m.org_id = sqlc.arg(org_id)
    UNION ALL
    SELECT c.site_id
    FROM app.org_memories m
    JOIN app.chat_logs c
      ON m.source_kind = 'chat_log' AND c.id = m.source_id AND c.org_id = m.org_id
    WHERE m.id = sqlc.arg(id) AND m.org_id = sqlc.arg(org_id) AND c.site_id IS NOT NULL
) src
LIMIT 1;

-- name: CountUnreadReviewActivity :one
SELECT count(*)::bigint AS count
FROM app.review_activity a
WHERE a.org_id = sqlc.arg(org_id)
  AND a.room_id = sqlc.arg(room_id)
  AND (a.site_id IS NULL OR EXISTS (
    SELECT 1 FROM app.project_room_sites rs
    JOIN app.sites site ON site.id = rs.site_id AND site.org_id = rs.org_id
    WHERE rs.org_id = a.org_id AND rs.room_id = a.room_id AND rs.site_id = a.site_id
  ))
  AND a.actor_user_id <> sqlc.arg(user_id)
  AND a.created_at > COALESCE(
        (SELECT s.last_read_at FROM app.review_read_state s
          WHERE s.room_id = a.room_id AND s.org_id = a.org_id AND s.user_id = sqlc.arg(user_id)),
        '-infinity'::timestamptz);

-- name: PageSiteFeedComments :many
SELECT id, org_id, subject_type, subject_id, author_user_id, body, mentioned_user_ids, created_at
FROM app.post_comments
WHERE org_id = sqlc.arg(org_id)
  AND subject_type = 'site'
  AND subject_id = sqlc.arg(site_id)
  AND (created_at, 'feed'::text, id::text) > (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_kind)::text, sqlc.arg(cursor_id)::text)
  AND created_at <= sqlc.arg(watermark)::timestamptz
ORDER BY created_at ASC, id::text ASC
LIMIT sqlc.arg(lim);

-- name: PageSiteRoomThreads :many
SELECT t.id, t.org_id, t.room_id, t.site_id, t.version_id, t.content_hash, t.page,
       t.anchor_kind, t.anchor, t.anchor_state, t.status, t.created_by, t.created_at,
       t.resolved_by, t.resolved_at
FROM app.review_threads t
JOIN app.project_room_members m
  ON m.room_id = t.room_id AND m.org_id = t.org_id AND m.user_id = sqlc.arg(user_id)
JOIN app.project_room_sites rs
  ON rs.room_id = t.room_id AND rs.site_id = t.site_id AND rs.org_id = t.org_id
WHERE t.org_id = sqlc.arg(org_id)
  AND t.site_id = sqlc.arg(site_id)
  AND (t.created_at, 'room'::text, t.id::text) > (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_kind)::text, sqlc.arg(cursor_id)::text)
  AND t.created_at <= sqlc.arg(watermark)::timestamptz
ORDER BY t.created_at ASC, t.id::text ASC
LIMIT sqlc.arg(lim);

-- name: PageReviewReplies :many
SELECT id, org_id, thread_id, author_user_id, body, created_at
FROM app.review_replies
WHERE org_id = sqlc.arg(org_id)
  AND thread_id = sqlc.arg(thread_id)
  AND (created_at, id::text) > (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_id)::text)
  AND created_at <= sqlc.arg(watermark)::timestamptz
ORDER BY created_at ASC, id::text ASC
LIMIT sqlc.arg(lim);

-- name: GetReadableReviewThread :one
SELECT t.id, t.org_id, t.room_id, t.site_id, t.version_id, t.content_hash, t.page,
       t.anchor_kind, t.anchor, t.anchor_state, t.status, t.created_by, t.created_at,
       t.resolved_by, t.resolved_at, m.role
FROM app.review_threads t
JOIN app.project_room_members m
  ON m.room_id = t.room_id AND m.org_id = t.org_id AND m.user_id = sqlc.arg(user_id)
JOIN app.project_room_sites rs
  ON rs.room_id = t.room_id AND rs.site_id = t.site_id AND rs.org_id = t.org_id
WHERE t.id = sqlc.arg(id) AND t.org_id = sqlc.arg(org_id);

-- name: PageRoomThreads :many
SELECT t.id, t.org_id, t.room_id, t.site_id, t.version_id, t.content_hash, t.page,
       t.anchor_kind, t.anchor, t.anchor_state, t.status, t.created_by, t.created_at,
       t.resolved_by, t.resolved_at
FROM app.review_threads t
JOIN app.project_room_members m
  ON m.room_id = t.room_id AND m.org_id = t.org_id AND m.user_id = sqlc.arg(user_id)
JOIN app.project_room_sites rs
  ON rs.room_id = t.room_id AND rs.site_id = t.site_id AND rs.org_id = t.org_id
WHERE t.org_id = sqlc.arg(org_id)
  AND t.room_id = sqlc.arg(room_id)
  AND (t.created_at, t.id::text) > (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_id)::text)
  AND t.created_at <= sqlc.arg(watermark)::timestamptz
  AND (NULLIF(sqlc.arg(filter_version)::text, '')::uuid IS NULL OR t.version_id = NULLIF(sqlc.arg(filter_version)::text, '')::uuid)
  AND (NULLIF(sqlc.arg(filter_after)::text, '')::timestamptz IS NULL OR t.created_at >= NULLIF(sqlc.arg(filter_after)::text, '')::timestamptz)
  AND (NULLIF(sqlc.arg(filter_before)::text, '')::timestamptz IS NULL OR t.created_at < NULLIF(sqlc.arg(filter_before)::text, '')::timestamptz)
  AND (sqlc.arg(filter_type)::text = ''
    OR (sqlc.arg(filter_type)::text = 'image' AND t.anchor_kind = 'point' AND jsonb_typeof(t.anchor->'image') = 'object')
    OR (sqlc.arg(filter_type)::text = 'point' AND t.anchor_kind = 'point' AND NOT (t.anchor ? 'image'))
    OR (sqlc.arg(filter_type)::text IN ('text','component','page') AND t.anchor_kind = sqlc.arg(filter_type)::text))
ORDER BY t.created_at ASC, t.id::text ASC
LIMIT sqlc.arg(lim);

-- name: PageRoomCandidates :many
SELECT c.id, c.org_id, c.room_id, c.site_id, c.base_version_id, c.base_content_hash, c.content_hash,
       c.diff_hash, c.summary, c.state, c.created_by, c.created_at, c.approved_by, c.approved_at,
       c.rejected_by, c.rejected_at
FROM app.review_candidates c
JOIN app.project_room_members m
  ON m.room_id = c.room_id AND m.org_id = c.org_id AND m.user_id = sqlc.arg(user_id)
WHERE c.org_id = sqlc.arg(org_id)
  AND c.room_id = sqlc.arg(room_id)
  AND (c.created_at, c.id::text) > (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_id)::text)
  AND c.created_at <= sqlc.arg(watermark)::timestamptz
ORDER BY c.created_at ASC, c.id::text ASC
LIMIT sqlc.arg(lim);

-- name: ListCandidatesForArtifact :many
SELECT id, org_id, room_id, site_id, base_version_id, base_content_hash, content_hash, diff_hash,
       summary, state, created_by, created_at, approved_by, approved_at, rejected_by, rejected_at
FROM app.review_candidates
WHERE org_id = sqlc.arg(org_id) AND site_id = sqlc.arg(site_id) AND content_hash = sqlc.arg(content_hash);

-- name: PageReviewAnchorRevisions :many
SELECT id, org_id, thread_id, anchor_kind, anchor, page, anchor_state, reason, actor_user_id, created_at
FROM app.review_anchor_revisions
WHERE org_id = sqlc.arg(org_id) AND thread_id = sqlc.arg(thread_id)
  AND (created_at, id::text) > (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_id)::text)
  AND created_at <= sqlc.arg(watermark)::timestamptz
ORDER BY created_at ASC, id::text ASC
LIMIT sqlc.arg(lim);
