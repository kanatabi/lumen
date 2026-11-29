# lumen — Blog Backend Design Document

Part of the [`omicron`](https://github.com/kanatabi/omicron) superproject. The
REST API + content pipeline that
[`earendil/`](https://github.com/kanatabi/earendil) (frontend) consumes. The FE
renders BE payloads **as-is**: ordering, curation, read-times, and previews are
decisions made here; diagram rendering is the FE's (Route B, §3). If the FE ever has to
post-process data, this document was not followed.

Status: **design only** — implementation not started. (A throwaway healthz-only
Go stub existed in the pre-submodule workspace for k3d wiring tests; it
implements nothing here.) The real service will live in this repo.

Deployment context (see the superproject
[`INFRA_ARCHITECTURE.md`](https://github.com/kanatabi/omicron/blob/main/INFRA_ARCHITECTURE.md)
+ [`AGENTS.md`](https://github.com/kanatabi/omicron/blob/main/AGENTS.md)): Go
service, 2 replicas, **ClusterIP only — no public ingress, ever**. SSR pods call
it via `API_BASE` (internal DNS); the browser reaches it *only* through the
frontend's same-origin relays (`/api/*` today; `/media/*` and `/feed.xml` per
§5/D2). Search runs on Meilisearch (worker-2), storage on Patroni Postgres.

## 1. API Contract

Mirror of `earendil/src/lib/api/client.ts::BlogApi` — **the FE interface is the
source of truth**; a drift between the two is a bug in whichever moved.

```
GET /api/posts?offset&limit&tag&from&to&readMin&readMax&sort → { total, items: PostSummary[] }  // tag repeatable (OR); from/to + readMin/readMax inclusive windows; sort whitelist
GET /api/posts/:slug               → PostDetail
GET /api/search?q&offset&limit&tag&from&to&readMin&readMax&sort → { total, items: PostSummary[] } // ranked, paginated (/search page); facets as on /api/posts
GET /api/search/suggest?q&limit    → { results: PostSummary[] }        // capped launcher (⌘K palette)
GET /api/photos?limit              → { total, items: Photo[] }         // /gallery masonry — BE serves gallery=true ONLY (curation flag; collection is admin-internal and never filters this list)
GET /api/photos/featured           → Photo | 404                       // kept for BE parity; the FE hero is a static identity asset — no consumer today
GET /api/tags                      → Tag[]                             // home rail widget: featured AND posts>0, counts + order curated by the desk
GET /api/feed.xml                  → RSS 2.0                           // absolute URLs built from ORIGIN (FE consumer lands at earendil M8)
```

```
PostSummary = {
  slug: string
  title: string
  subtitle: string           // secondary headline, shown in every listing
  preview: string            // BE-owned display text (article opening is fine); FE only line-clamps
  date: string               // ISO 8601
  readTime: number           // minutes, computed AT PUBLISH from final content
  thumbnail: string | null   // URL; null ⇒ listings render text-only
}

PostDetail  = PostSummary & {
  tags: string[]
  content: string            // raw Markdown, ```mermaid fences INTACT (§3: FE renders them)
}

Photo = { src, alt, width, height }   // natural dimensions; mixed aspect ratios are the point
Tag   = { name: string, posts: number }  // posts = corpus count carrying the tag
```

Semantics the FE depends on:

- **`/api/tags` is curation, not aggregation-from-Postgres.** *(Amended
  2026-11-15 — the counter column DIED (migration 0008): the published
  count per tag now derives at READ from the search engine's facet
  distribution (`status = published` filter), merged into the DB's tag
  list by the service. The index is re-enqueued on every save, so it is
  the freshest copy of tag usage; a stored counter was a third copy that
  lagged (the update path never recomputed it — the tag-desk zero). If
  read-path optimization is ever needed, the cache layer (Redis) is the
  sanctioned place — never a DB column. The BE still sorts and ships the
  payload as-is — the FE never counts, filters, or sorts.)* Counts are
  eventually consistent at the index queue's latency (sub-second); the
  DB's junction remains truth for REFERENCES (any status: the delete
  guard, the used-by roster).

- **`/api/posts` order is curation.** The home feed renders exactly this order,
  paginated — an explicit rank column, not merely date desc (date is displayed,
  not decided by consumers). `total` reflects the full (tag-filtered) count.
- **`tag` filtering is server-side** (Postgres), repeatable and **OR-matched** (`ANY`):
  the search rail ships the selected set; the FE never filters arrays. `from`/`to` are an
  inclusive window on the post date, applied together with tags (and with `q` on search).
- **`readMin`/`readMax`** are an inclusive minute window on `readTime` (computed at
  publish), and **`sort`** accepts `newest|oldest|quickest|longest|relevance`
  (`relevance` = search scoring, the implicit default when `q` is present). Absent `sort`
  means curation order — the home feed never sends it, and only an explicit pick
  re-orders the result set.
- **`q` search is ranked** (Meilisearch relevance). `total` must be the real
  hit count for the "N posts" line. Suggest = same engine, low cap, no
  pagination; it is the only call a browser makes directly.
- Field presence: `subtitle`/`preview` may be `null`-ish, and `thumbnail` is
  `string | null` — but keys are **always present**; the FE types are
  non-optional. Unknown slug ⇒ `404`. No auth on reads (yet).

## 2. Publish-time derivations (never request-time)

At publish — not on GET: `readTime` (word count of final content), `preview`
(explicit author text, default = first paragraph), media garbage-collection, Meilisearch upsert, Postgres row write — one unit of
work. Re-publishing unchanged inputs must produce byte-identical outputs so
deterministic caches (see `immutable` in §5) never invalidate falsely.

## 3. Diagram Rendering (Route B — raw fences, FE renders)

> **Adopted cross-repo decision.** The client-side pipeline `earendil` shipped (its
> "Route B": `AGENTS.md` §7, adoption record in its `PLAN.md`) is the contract. The former
> publish-time SVG rendering described here ("Route A") was evaluated and **rejected** —
> do NOT build a mermaid render step.

The backend's entire job with diagrams: **carry the source through untouched.**

- `content` is stored and served as raw Markdown **including ` ```mermaid ` fences** — no
  rewriting, no pre-validation, no SVG generation. Malformed fences fail gracefully in the
  FE (the source is revealed), so the API never needs diagram-grammar opinions.
- One payload serves both palettes: the FE themes from its own token contract (`--diagram-*`
  → mermaid redux themes) and re-renders on theme flip. The API never needs to know which
  theme a reader uses.
- The FE renders client-side: fence → Shiki bypass → SSR placeholder (the shimmer skeleton)
  → hydration lazy-loads pinned `mermaid@12.2.0` → themed SVG; click → lightbox; JS-off /
  parse-failure reveal the escaped source. Authoritative description: `earendil`
  `DESIGN.md` §6.5 + `AGENTS.md` §7.

## 4. Search Index (Meilisearch)

Index `posts`; documents carry display fields only
(`slug, title, subtitle, tags, preview, date, readTime, thumbnail`) + `content`
indexed as searchable-only (never returned). Result pages hydrate summaries
from Postgres by id so the index can never drift the §1 shape.

- **Serving model (owner ruling, 2026-11-08):** Meilisearch is the READ PATH —
  `GET /api/posts`, `GET /api/photos` and both search faces answer from the engine;
  Postgres is the source of truth: writes, point reads (slug, featured, vocabulary)
  and hydration. Hydration RE-CHECKS truth (published/gallery at the DB edge too),
  so a lagging index can at worst omit a just-committed row — never leak one.
  Failure posture: **pure engine** — lists/search 503 when it is down, loudly; no
  silent Postgres fallback, no untested dual path.
- **Async indexing (same ruling; river v0.51.1):** the queue IS Postgres tables;
  index jobs commit transactionally INSIDE §2's publish unit of work (InsertTx —
  "row written but index job lost" becomes structurally impossible, and no Redis
  enters the 2 GB budget). Jobs carry IDS only; workers re-read current truth, so
  retries converge, edit bursts coalesce (uniqueness by args), and vanished rows
  delete their docs — the index reconciles toward Postgres, never away from it.
  The visible cost is honest: the feed is a projection, consistency window equals
  the drain time (sub-second local; seed/tests drain before asserting).
- searchable & boosted: `title^3, subtitle^2, tags, preview, content` — attribute
  ORDER is the mechanism; `content` is searchable-but-never-returned (display
  truth is hydrated — §4's original promise kept structural); `rank`, `day`
  (yyyymmdd int) and `readTime` are SORTABLE attributes, so curation determinism
  survives the engine; relevance ordering is the engine's own (contract assertions
  for search/suggest moved to rules — the mock's naive score is a fixture, not the spec)
- `GET /api/search` → ranked + paginated + exact `total`
- `GET /api/search/suggest` → same engine, `limit` default 8, no pagination
- typo tolerance on (it's a blog, not a database console)
- **Photos ride the same engine for the admin door only** (§8
  `GET /admin/search`): a second index `photos` with documents
  `id, alt, collection, gallery`; searchable `alt^2, collection` — the
  vocabulary curators actually remember. Public §1 search never reads it;
  gallery=false photos may, because the admin palette must find everything.
  The §8 `tags` group DOES ride the index since the 2026-11-10 owner ruling —
  docs are {id, name} ONLY (matching, no facts): typo tolerance is one story
  across posts/photos/tags. Counts and `featured` hydrate from Postgres per
  response, so the index can never drift a vocabulary truth. The superseded
  doctrine ("a name, not a document") held only while prefix LIKE was the
  best the engine could offer names; the mutation wiring (index_tag jobs +
  rename fan-out to post docs) is the same §2 pattern everything else uses.

## 5. Media Serving — ✅ RESOLVED (D1) **revised**: object storage + CDN, upload via lumen

> **Decision (owner, 2026-11-08, second pass):** the first resolution (media bytes
> riding the SSR relay at `/media/*`) is **superseded**: media lives in an
> **S3-compatible object store fronted by a CDN**; `Photo.src` is an **absolute CDN
> URL** and browsers fetch it from the CDN directly — third-party public edge, so
> "exactly one public ingress *of ours*" stays literally true, and image bytes never
> touch the VPS pods. **Upload is backend-relay**: the portal posts multipart to
> lumen (`§8`), lumen probes dims + strips EXIF *before* the object is public,
> stores, and returns the URL. Presigned-direct upload (browser → bucket) is
> recorded as the future scale option — it would need a confirm step + post-upload
> probe, and the portal contract (`addPhoto → Photo`) is written so the swap touches
> no UI code. **Provider choice (S3 / R2 / Wasabi / …) = owner call, open**
> (`mellon/PLAN.md` HUMAN-GATE ledger); values (bucket, endpoint, CDN base, creds)
> live in Bao per §5-of-INFRA, schema in `env.yaml.sample`.

Keys are content-addressed — `media/<sha[:2]>/<sha>.<ext>` after a decode-and-
REBUILD pass (EXIF and every ancillary chunk die by construction: the re-encoded
artifact carries what the encoder writes, not what arrived — proven by a test that
splices a fake APP1/Exif segment and demands its absence in the output). Same bytes
⇒ same key forever, so `immutable` Cache-Control here is honest and dedupe is free.
DEV ENDPOINT: gofakes3 — embedded in the integration battery, `make devs3` for the
manual loop; MinIO withdrew its public images and LocalStack v4+ demands an auth
token (2025's registry rug-pull), and the relay speaks real SigV4 S3 regardless:
HUMAN-GATE #9 stays a VALUES decision (Bao config), never an architecture one.
Formats pinned jpeg|png, loud 415 elsewhere (webp awaits a trusted encoder —
recorded, not silently dropped); the content type is what the DECODE says,
never the client's header. Caps (2026-11-23): **100 MB** on the multipart body
(413 copy: `upload exceeds 100 MB`, derived from `media.MaxBytes` via
`MaxLabel()` — one constant, one message) and a **60 MP pixel guard** —
`image.DecodeConfig` runs BEFORE the decode (header-only: no pixels
allocated yet), and a header declaring more than 60 MP dies with 415 copy
`W×H is N MP — the cap is 60 MP`. The division of labor: the byte cap
bounds abuse, the pixel guard bounds MEMORY (a few MB of PNG can declare
gigapixels; 60 MP ≈ 100 MB raw + ~90 MB decoded YCbCr + re-encode buffer,
which fits the 768Mi pod limit — above that the decode heap is unbounded
relative to file size); the pod budget is headroom, the guard is the bound.

Diagrams, gallery photos, and thumbnails are owned here; API responses carry URLs
**the FE renders unchanged** — the FE never assembles media paths (unchanged rule,
now pointing at the CDN instead of the relay).

~1. **(Superseded) Extend the SSR relay: `/media/*` → `API_BASE/media/*`.**~ Kept
for the record: it was D1's first answer (same-origin pattern as `/api`, bytes
through Node pods). Replaced by the CDN shape above; the earendil `/media/*` relay
work in INFRA Phase 10 is cancelled accordingly.
2. **Object storage (MinIO/S3/R2) for media only.** — **now the decision**, with
the relay-upload ingestion path instead of direct browser→bucket credentials.

## 6. Data Model (sketch)

- `posts(id, slug, title, subtitle, preview, content_md /* raw Markdown, fences
  intact — §3 Route B, no rendered variant */, rank, status ENUM, rev, date,
  published_at, word_count, read_time, thumbnail, deleted_at, content_hash)`
  — realized (M3): `deleted_at` soft-deletes and slug uniqueness is PARTIAL
  (`WHERE deleted_at IS NULL`): deleting FREES the slug while history keeps its
  row for the GC window; `content_hash` makes §2's re-publish idempotence
  checkable (byte-identical input = no-op, rank unmoved)
- `users(username u, passhash /* argon2id + per-user salt (owner decision
  2026-11-08: credentials move from env/Bao to the DB, hashed; env-credential era
  superseded — the Bao seed now holds only the JWT signing key) */, token_version
  /* bumped by logout; every JWT carries `tv` and must match */)` — one row today,
  the shape stays multi-user-honest without RBAC being real (Parked in mellon PLAN)
- `tags(id, name u, posts, featured)`, `post_tags(post_id, tag_id, position)`
  — counts publish-maintained AND TOTAL (0005 era: the recompute rewrites EVERY
  row's count, so a tag whose last published post died reads 0, not a ghost);
  `featured` (was `cloud` until migration 0005 — the name kept colliding with
  "the infrastructure cloud"; `featured` now matches photos' flag of the same
  purpose) is curated MEMBERSHIP distinct from FK vocabulary, promoted ONLY by
  the mellon tag desk (PATCH featured) — no arithmetic auto-promotes; the public
  `/api/tags` widget serves `featured AND posts > 0` (a featured tag at zero is
  ready, not display-worthy); `position` preserves author-declared tag ORDER — the
  first live diff against the mock proved tag order is payload, not alphabet
- `photos(id, src, alt, width, height, sort, featured bool, gallery bool, collection)`
  — `featured` answers `GET /api/photos/featured`; **`gallery` is the public
  curation flag** (uploads default false; only `gallery=true` reaches §1);
  `collection` is admin-internal theming (null = uncategorized)
- `collections(id, name u)` — curation vocabulary, admin-internal: the blog does
  NOT browse by collection (yet); public list ignores it entirely
- `media_assets(id, path u, sha256, kind, post_slug, nth, created_at)` — the M5
  upload relay writes `kind='upload'` rows (content-addressed path + hash = the
  dedupe and the GC handle in one); fenced-media rows land with the publish
  pipeline's hardening pass

## 7. Open Questions

- ~~**D1** — media path~~ **RESOLVED (revised)**: object storage + CDN with
  **backend-relay upload** (§5 header, owner second pass 2026-11-08); provider
  choice remains with the owner (`mellon/PLAN.md` ledger); execute in Phase 10.
- **D2** — RSS: browser fetches `/feed.xml` at the blog origin; needs either a
  thin FE route `/feed.xml` → `API_BASE/api/feed.xml`, or listing the feed
  under D1's relay decision. Recommend bundling with D1.
- ~~Authoring UI~~ **RESOLVED**: it is **mellon** — see `../mellon/DESIGN.md` (UI-only
  portal) and §8 below (its write contract). Publish auth = lumen-minted sessions;
  the `fzr-portal` AppRole lives server-side (§9).
- Upload pipeline (photo thumbnails/derivatives): deferred until real uploads
  exist; today `Photo` is single-size + natural dims and the FE scales via CSS.
- Contract changes: coordinated in one commit set — §1 here **and**
  `BlogApi`/types/mock in `earendil`. The FE mock corpus (12 posts, featured
  photo, "queue" search hits) doubles as the acceptance fixture.

## 8. Admin API (mellon's contract)

The write half of the service. **Never consumed by earendil** — the blog's read path is
§1 only; the portal (`../mellon`) is the sole client, through its same-origin relay
(UI holds no credentials; doctrine in mellon's DESIGN §2).

Auth (owner decisions, 2026-11-08): **JWT sessions**. `POST /admin/session` checks
credentials (argon2id, `users.passhash` — §6) and mints an HS256 token, claims
`{ sub, iat, exp, tv, jti }`: **TTL 12h**, `tv` = the user's `token_version`, `jti` a
random id. Verification = pinned-HS256 signature (no `alg` negotiation — the classic
JWT foot-guns stay shut) **AND** one indexed row read (`tv` match). That read buys what
pure statelessness cannot: **real revocation** — logout bumps `token_version` and every
outstanding token for the account dies instantly. Revocation is non-negotiable because
the portal is PUBLIC (`console.gofar.id`, INFRA amendment 2026-11-08); a stolen 12h
bearer must not outlive the logout button. **No refresh tokens** (owner ruling: re-login
at 12h is the design — rotation machinery is not worth its theft surface for one user).
The signing key is `SESSION_JWT_SECRET` (32 bytes, generated at bootstrap, lives in
Bao `lumen/{env}` — §5-of-INFRA seed list; never in git). The public login endpoint
MUST be throttled (§8 rules) — single user + public URL makes credential stuffing *the*
attack; argon2id makes each guess expensive, the throttle makes them rare. Session
state is minted *here*; mellon only carries it (cookie + relay), and honors
`expiresIn` for its cookie lifetime.

**The passkey method (the auth-method seam, C1, 2026-11-25).** Every login
method normalizes to begin → finish → the ONE mint. WebAuthn: the private key
never leaves the authenticator; `webauthn_credentials` (0012) holds the public
half keyed on `users.id` (the credential's userHandle) plus the WebAuthn
flags the validator reads back: `backup_eligible` (BE — invariant; a synced
passkey is BE=1 and every login compares it) and `backup_state` (BS —
refreshed on login; BE=0 + BS=1 is illegal). Login is
DISCOVERABLE — no username, the assertion names the credential and its owner,
and a mismatched pair is the one denial voice. The relying party is the
REGISTRABLE DOMAIN (`gofar.id`), not the console host: one shared admin serves
console AND staging-console, so the credential space is shared on purpose (the
recorded trade-off). The identity arrives as `LUMEN_WEBAUTHN_RP_ID` +
`LUMEN_WEBAUTHN_ORIGINS` (comma list) on the admin plane; unset = the method is
absent (routes answer "no such method", the methods probe omits it).
Registration is authenticated and honors the must-change 428 gate; it never
bumps `token_version` (it changes what can AUTHENTICATE, not what the session
may do), while disabling does. A replayed assertion is refused by the
signature counter (the library's clone warning; 0 → 0 never warns).

```
POST   /admin/session                      → { token: JWT, expiresIn } (seconds —
                                             mellon sets its cookie maxAge from it;
                                             camelCase per the AdminApi spec — the
                                             snake_case drift was fixed live, see
                                             milestone history, by the Postman walk)
DELETE /admin/session                      → 204: bumps users.token_version (revoking
                                             every outstanding token) — mellon calls
                                             it best-effort at "end session", then
                                             clears its cookie regardless (the cookie
                                             is the portal's; the REVOCATION is ours)
GET    /admin/session/auth/methods          → { methods: ["password","passkey"] } —
                                             the login UI's capability probe (passkey
                                             omitted when the admin has no rp identity)
POST   /admin/session/webauthn/login/begin   → { state, options } — PUBLIC, discoverable
                                             (no username). `state` is the HMAC'd,
                                             5-minute carriage of the library's SessionData
POST   /admin/session/webauthn/login/finish  → the SAME payload as POST /admin/session;
                                             the mint happens here (replay = the counter
                                             tripwire, never a second session)
GET    /admin/session/webauthn               → { passkeys: [{ id, label, createdAt,
                                             lastUsedAt }] } — the caller's own rows
POST   /admin/session/webauthn/register/begin → { state, options } — AUTHENTICATED; the
                                             credential binds to the session's user
POST   /admin/session/webauthn/register/finish → 201 { passkey: { id, label, createdAt } };
                                             409 when the credential id already exists
DELETE /admin/session/webauthn/:id           → 204; the WHERE carries user_id (own rows only)
GET    /admin/posts?status&tag&sort&dir&page&q → paged envelope { total, items, page,
                                             pageSize } (§1 shape + status; sort =
                                             updated|created|published|title, dir =
                                             asc|desc, default updated/desc, page
                                             1-based clamp, pageSize 20; rows carry
                                             createdAt + publishedAt|null). q NON-
                                             EMPTY routes the desk to the ENGINE:
                                             typo tolerance over the whole corpus,
                                             facets (status/tag/window) ride along,
                                             order becomes RELEVANCE (sort pauses —
                                             the UI says so), total = full match count
GET    /admin/posts/:slug                  → the editor's door: FULL detail incl.
                                             drafts/unpublished, rev, createdAt/
                                             publishedAt/updatedAt (§1 shape + admin
                                             fields); 404 honest
POST   /admin/posts                        → create draft; body = PostDetail minus
                                             readTime (derived at publish)
PUT    /admin/posts/:slug                  → update draft (optimistic-locked rev)
POST   /admin/posts/:slug/publish          → the §2 unit of work: derivations,
                                             Postgres row, Meilisearch upsert,
                                             media GC — one transaction, idempotent
POST   /admin/posts/:slug/unpublish        → unpublished (the §4 machine: draft →
                                             published ⇄ unpublished; a shipped post
                                             NEVER returns to draft); 409 otherwise
DELETE /admin/posts/:slug                  → soft-delete (retain media for GC window)
GET    /admin/photos?collection&gallery&from&to&sort&dir&page&q → paged envelope
                                             { total, items, page, pageSize } (collection
                                             repeated = OR, 'uncategorized' = null
                                             bucket; from/to inclusive on createdAt;
                                             sort = created|title|collection, default
                                             created/desc; pageSize 24). q routes to
                                             the engine — collection/gallery facets
                                             ride, from/to CANNOT (PhotoDoc carries no
                                             day attribute); the desk visibly disables
                                             window chips while searching
POST   /admin/photos  (multipart)          → relay to object store (§5): probe dims
                                             + strip EXIF server-side BEFORE the
                                             object is public, return Photo with the
                                             absolute CDN src (§1 shape); fresh
                                             photos: gallery=false, collection=null.
                                             OPTIONAL 'exif' field (Round B
                                             2026-11-22): mellon's client-side capture
                                             (exifr, curated keys) — lumen stores ONLY
                                             the allowlisted subset (takenAt/camera/
                                             lens/shutter/iso/aperture; GPS denied by
                                             CONSTRUCTION — not a key) as photos.exif
                                             jsonb; malformed = 400; strip promise
                                             unchanged (lumen never parses metadata).
                                             Caps (2026-11-23): 100 MB body → 413
                                             ("upload exceeds 100 MB"); >60 MP header
                                             → 415 ("W×H is N MP — the cap is 60 MP",
                                             DecodeConfig probe BEFORE the decode —
                                             the OOM bound; 768Mi is the headroom)
PATCH  /admin/photos/:id                   → curation metadata {alt?, collection?,
                                             gallery?}; last-write-wins (photos carry
                                             no rev — single-author album truth)
GET    /admin/photos/:id                   → single photo (the portal's detail page;
                                             404 honest)
GET    /admin/photos/:id/references        → posts whose content embeds the photo's
                                             src (content scan). Feeds the delete
                                             dialog's warn-list — deletion is NEVER
                                             blocked; the human decides with full
                                             information (owner call 2026-11-08)
DELETE /admin/photos/:id                   → removes the library row AND best-effort deletes the
                                             OBJECT (owner call 2026-11-22, amending the
                                             keep-until-GC line): row FIRST — the request's
                                             contract — then the media_assets ledger resolves
                                             the key (suffix-join on src) and the store delete
                                             rides as an epilogue whose failure logs LOUD but
                                             never fails the request; a sibling photo row
                                             sharing the content-addressed object KEEPS it alive
                                             (dedupe), and an unresolved ledger row skips the
                                             delete honestly (never guesses). Citing posts show
                                             a broken picture until edited
GET    /admin/collections                  → curation vocabulary (name + photo count;
                                             admin-internal — no public browse axis)
POST   /admin/collections                  → create a collection; name slugified,
                                             409 on duplicates (same semantics as tags)
GET    /admin/tags                         → vocabulary (every created tag, used
                                             or not; counts = published posts; rows
                                             carry `featured` + createdAt/updatedAt —
                                             migration 0006; ?order=newest serves the
                                             dashboard's recency card)
GET    /admin/tags/search?q&page&pageSize  → desk bar: ENGINE fuzzy over the whole
                                             vocabulary, {total, items} hydrated from
                                             truth in relevance order; 400 without q
PATCH  /admin/tags/bulk                    → {names[], featured}: one tx; response
                                             counts rows that ACTUALLY changed (zero
                                             is a truthful "already")
PATCH  /admin/tags/{name}                  → {name?, featured?}: rename propagates
                                             to every referencing post (id-keyed
                                             FKs — free), collisions 409; featured
                                             is the desk's manual widget promotion
DELETE /admin/tags/{name}                  → refuses 409 while ANY live (non-
                                             soft-deleted) post references it —
                                             the message NAMES the count; 204
                                             when free, 404 unknown
POST   /admin/tags                         → create a vocabulary entry; name is
                                             slugified, 409 on duplicates — the
                                             portal creates eagerly, saves never
                                             guess which names are new
GET    /admin/search?q                     → { posts, photos, tags } — the
                                             palette's content door: posts incl.
                                             drafts (Meilisearch), photos on alt +
                                             collection (§4 admin index), and tags
                                             as a VOCABULARY prefix match from
                                             Postgres — a name lookup, not a
                                             relevance search; selecting one
                                             filters the post list, never opens a
                                             tag page. ≤8 each, no pagination
                                             (finder, not browse axis). Public §1
                                             search stays posts-only
GET    /admin/bao/paths                    → list metadata, policy-scoped mounts only
                                             (§9 — the portal's env/app picker)
GET    /admin/bao/:app/:env                → read current data (?version=N for a pin)
GET    /admin/bao/:app/:env?meta           → version list (history panel, CAS numbers;
                                             presence flag, not value — mirrors the
                                             mellon relay's contract shape)
PUT    /admin/bao/:app/:env                → CAS write ({data, cas}); returns the new
                                             version. The FOUR operations above are
                                             the ENTIRE surface (§9: thin, explicit —
                                             no proxying sys/, nothing else added at
                                             any time)
# tasks: cms plane (staging/production DB), admin=false in the matrix
GET    /admin/task-projects                   → { projects } — membership-scoped, the
                                             caller's role + live task/open counts
POST   /admin/task-projects                   → 201 { project } (creator = first admin)
GET    /admin/task-projects/{id}/members      → { members } (membership-scoped; name = display name)
GET    /admin/task-projects/{id}/people?q=    → { people } — invite typeahead (project admin):
                                             username/display-name prefixes or an EXACT email;
                                             members/pending invitees/disabled excluded
PATCH  /admin/task-projects/{id}              → { ok } (project admin)
DELETE /admin/task-projects/{id}              → 204 — SOFT delete (deleted_at)
POST   /admin/task-projects/{id}/complete     → { ok, completed } (completed_at; false reopens)
POST   /admin/task-projects/{id}/invites      → 201 { invite } (username resolved; 24h TTL)
DELETE /admin/task-projects/{id}/invites/{iid}→ 204
DELETE /admin/task-projects/{id}/members/{user} → 204 (last admin = 409; unassigns their tasks)
POST   /admin/task-projects/{id}/members/{user}/role → { ok } (last admin = 409)
GET    /admin/task-invites                    → { invites } — the caller's pending inbox
POST   /admin/task-invites/{id}/accept        → { invite } (410 expired — the row is consumed)
POST   /admin/task-invites/{id}/decline       → 204
GET    /admin/tasks?view=today|upcoming|all&project= → { projects, tasks, stats } — the
                                             grouped workspace (My day = due today + open overdue)
POST   /admin/tasks                           → 201 { task } (assignee MUST be a member)
GET    /admin/tasks/{id}                      → { task, subtasks, comments, activity } (one snapshot)
PATCH  /admin/tasks/{id}                      → { task } — three-way presence: absent leaves,
                                             null clears (dueAt/assignedTo), a value sets
POST   /admin/tasks/{id}/toggle               → { task } (done/done_at atomically)
DELETE /admin/tasks/{id}                      → 204 — SOFT delete
POST   /admin/tasks/{id}/subtasks             → 201 { subtask }
PATCH  /admin/tasks/{id}/subtasks/{sid}       → { subtask }
DELETE /admin/tasks/{id}/subtasks/{sid}       → 204
POST   /admin/tasks/{id}/comments             → 201 { comment } (+ the activity row)
DELETE /admin/tasks/{id}/comments/{cid}       → 204 (author or project admin)
GET    /admin/task-stats                      → { stats } — open/dueToday/completedWeek/overdue
                                             in the client's X-Client-Timezone (UTC fallback)
GET    /admin/notifications?unread=&before=&limit= → { items, nextBefore } (TTL-filtered)
GET    /admin/notifications/unread-count      → { count }
POST   /admin/notifications/{id}/read         → 204 (foreign/expired/unknown = 404)
POST   /admin/notifications/read-all          → { updated }
POST   /admin/notifications                   → 201 { sent } — the SEND door: app-to-app,
                                             ONE shared token (LUMEN_NOTIFICATION_TOKEN), mounted
                                             only when configured; in-cluster only. Accepts `to`
                                             (usernames) or `toIds` (the cms tasks app) and an
                                             optional `env`
```

> **The people-label round (2026-11-29).** Every task reference stays a
> `users.id` UUID (`assigned_to`, memberships, invites); `assigneeName` and
> `creatorName` are read-only labels rendered from `users.display_name`, and
> `TaskMember` gained `name`. Comments, activity and invite copy still carry
> usernames — the deliberate boundary of this round. The invite typeahead is
> project-admin-only and matches username prefix (ranked first), display-name
> prefix, or an EXACT case-insensitive email (the `users_email_lower_key`
> index); email is a predicate, never a response field.

**The tasks application + notifications (2026-11-27; re-homed on the cms
plane 2026-11-29).** Tasks is lumen's first native application. It serves
from `lumen-staging`/`lumen-production` (`role=cms`) and its tables live in
that env's DB — the admin plane is control + identity only. `internal/tasks`
is a SELF-CONTAINED module whose seams are the authz principal, the scope
gate, and an `identity.Directory` (the admin's token-gated internal door):
the task DB has **no `users` table and no users FKs** (`0018_tasks_cms.sql`
is the cms bootstrap; `0014` stays the frozen admin-era file), so display names and
invite searches are hydrated through that seam, and a deleted account is
healed lazily on the next hydration (memberships/invites removed, refs
nulled, adminless projects repaired) — the admin can no longer call this
process synchronously. The trio
`tasks:create|update|manage` opens the workspace (reads and invite
acceptance need ANY of them); project MEMBERSHIP and role (admin|member)
are the room key, enforced inside every query — an id from the wire is
never evidence of access, and a non-member sees the one 404 denial voice.
Projects and tasks carry `deleted_at` (soft delete; no destructive verbs)
and projects carry `completed_at`; ordering columns do not exist by
decision (the portal sorts client-side). Day/week boundaries use the
client's `X-Client-Timezone` (IANA; UTC fallback; the admin image embeds
the zone database). A project may hold MANY admins; the last one cannot
leave (409), and deleting a user promotes the earliest remaining member —
or soft-deletes a memberless project — through the lazy repair above (the
legacy `role=all` dev plane keeps the in-process hook).

**The finance application (M0/M1, 2026-11-29).** Finance is the second native
application and follows the tasks plane rule: `internal/finance` mounts at
`/admin/finance/v1` on the CMS plane, its tables live in each env's DB
(`0020_finance_cms.sql`), and the admin plane owns only the scope catalog
(`0019_finance_scope.sql`) + identity. The schema has **no users FKs**:
workspace members, invites, expenses and ledger rows carry bare UUIDs,
hydrated through `LUMEN_IDENTITY_TOKEN`. Eleven scopes: `finance:read` is
the broad read (implying the five granular reads), writes are granular only
(`plan|budget|expense|contribution` + `workspace.manage`); ANY of them opens
the versioned API root, finer gates land per route. Money is BIGINT minor
units, assets positive/liabilities negative, and
`finance_accounts.balance_minor` is a maintained Postgres projection updated
in the ledger transaction — no Redis, no in-process finance cache, no new
DSN.

**M1 workspaces/members/invites:** every workspace query joins the caller's
membership; non-membership is the one 404, a member attempting an admin verb
is 403. Workspace creation requires `finance:workspace.manage` (there is no
role yet); update/archive/invites/roles require the scope AND the workspace
`admin` role; the store locks the workspace row before counting admins, so the last admin cannot be
demoted/removed (409). Invites are 7-day rows keyed
`(workspace_id, invitee_id)` — re-invite upserts the expiry, accept consumes
the row (expired = 410 then 404), and `GET /invites` is the caller's inbox.
Member names and the invite typeahead ride the existing identity door
(username/display-name prefixes or exact email; email never returns); a
missing identity is repaired lazily (orphan membership/invite removed,
adminless workspace promotes its earliest member, memberless workspace
archived). Workspace PATCH is versioned (`If-Match`, 409 carries
`currentVersion`).

**M2 plans/periods/budgets:** recurring plans generate periods from a
calendar anchor (weekly/monthly/quarterly/semiannual/yearly, month-length
clamped; the anchor is applied per n, so Jan 31 → Feb 28 → Mar 31, never a
drift after February). Fixed plans have one explicit period. `ensurePeriods`
creates missing rows with `ON CONFLICT (plan_id, starts_on) DO NOTHING` under
the plan row lock; only the creator copies the previous period, per
`budget_copy_mode` (`none`/`all`/`recurring_only`) and the per-category
recurring flag. The lazy path runs on plan/budget reads and the daily
`finance.period_tick` River job (23:55 Asia/Jakarta, 7-day lookahead,
`RunOnStart`). Categories are plan-specific; budget lines are independent
versioned resources (two admins editing different categories both succeed;
same-line conflict 409 with `currentVersion`); planned income is a period
field. Manual “copy last period” is a MERGE (missing lines only, income only
when zero). No whole-period budget PUT. The tick is registered by the
composition root through `queue.Options`, so `internal/queue` never imports
the finance module.

**M3 accounts/ledger:** accounts are workspace-level, signed (assets positive,
cards/loans negative), with the opening balance locked once ledger history
exists. Every actual money movement writes `finance_ledger_entries` and
updates `finance_accounts.balance_minor` in the same transaction; income is
`+`, expenses `−`, transfers are a paired `−/+` sharing `transfer_id`, and a
debt payment is a principal transfer plus an optional `interest` entry. The
ledger service locks account rows in UUID order, so opposite-direction
transfers cannot deadlock; `client_id` (UUID) makes income/transfers/debt
payments idempotent. Account setup is a workspace-admin action
(`finance:workspace.manage` + admin role); actual money movement uses
`finance:expense.write`. `opening + sum(ledger) = balance` is the
reconciliation invariant. The API exposes accounts, a keyset ledger, income,
transfers and debt payments; M4 will reuse `PostExpenseEntry` for basket
expenses.

**M4 expenses/baskets:** one basket purchase is `finance_expenses` plus
`finance_expense_items`; the server computes `amount = round(quantity × unit
price)` and `total = sum(items)`, and every item category must belong to the
expense's plan. Create/update/delete writes the header, items and the single
negative ledger entry with the balance projection in one transaction; the plan
and period are immutable, while a date change moves the period within the same
plan. Delete is soft and reverses the ledger/balance. Creating with a `clientId`
replays the existing basket (200). List reads are keyset-paginated and filter by
plan/period/category/account/text/date; the period slice is a thin wrapper over
the workspace query. M4 reuses the M3 `PostExpenseEntry` seam.

**M5 savings links/contributions:** `finance_plan_links` is the commitment
(source plan → target plan or target workspace; amount, cadence, envelope or
transfer, anonymous, auto-confirm, status/version). `EnsurePeriods` now also
tops up `finance_contributions` for active sourced links through the last
ensured period (unique `link_id,due_on`; cadence anchored on `starts_on` and
capped by `ends_on`). Confirm is a transaction: it claims the planned row,
checks membership in BOTH workspaces, locks the two asset accounts in UUID
order, writes the paired `kind=transfer` ledger entries with `contribution_id`
and moves balances; envelope mode writes no ledger. The target period is
resolved when it exists (again at confirm). Skip releases the source reserve;
pause/unlink delete only FUTURE planned rows — past-due unsettled rows stay
confirmable — and keep confirmed history. The daily tick runs auto-confirm
after period generation; due rows for `auto_confirm` links are confirmed once,
and lost source/target access (or an archived source/target plan/workspace)
pauses the link. Reads add
`plannedSavingsMinor` (sourced by a period), `fundedMinor` and
`savingsExpectedMinor` (targeting a period); the workspace overview reports
current-month workspace-contribution expected vs actual plus per-plan
funded/expected, including confirmed history from unlinked links. Target
periods are backfilled when a target plan's periods are ensured. Anonymous
hides `createdBy` from target-only callers and from the TARGET ledger entry
(the source ledger keeps the actor); the source view keeps it. Budget
`allocatedMinor` includes planned+confirmed savings sourced by the period.
Archiving a source or target plan, or a source/target workspace, pauses
affected links immediately (incoming target-plan links included); confirm
refuses to settle a contribution whose target plan is archived.

**M9 category sub-items/targets:** `finance_category_items` is the
plan-level detail-name catalog created from the Budget flow;
`finance_budget_subitems` is the period allocation. When a category has
allocations, the parent `finance_budget_lines.amount_minor` is derived as
their sum in the same transaction (read-only); with no allocations it stays
editable. Expense items are free text by default: an item without a
sub-item is always accepted, even when its category has period allocations
(unplanned spending is the normal case) and is stored with a NULL
`sub_item_id`. A supplied sub-item must be allocated to that category in that
period; only the expense period's allocations are selectable, and
`finance_expense_items.sub_item_id` is nullable for legacy free-text. A
metadata-only expense PATCH (description, account, date) preserves the item's
existing link or free-text history even after an allocation was added/deleted;
explicit item patches and creates re-validate supplied links strictly (an
unallocated id is still rejected). Deleting a line cascades its
period/category allocations while catalog names stay (archive/rename are
deferred). Budget copy (automatic/manual) share-locks the source lines present at copy
start, carries allocations and re-derives every copied line that carries
allocations from the TARGET allocations, so a source total edited mid-copy
never leaks. Plans gain
optional `target_minor`/`target_date` for funding progress. Migration 0021 is
cms-only; 0020 is frozen. Categories still belong to settings; sub-items are
created in Budget.

**M6 analysis:** the read model composes Tech Spec §5.8 without a new table.
Plan analysis returns the period's accrual (planned income, expense budget,
spent, remaining, allocated incl. planned savings, unallocated, debt
commitments), separate cash (asset balances, card outstanding, loan due,
cash-after-debt), earned income vs member contributions, funded/expected
savings, category budget-vs-actual rows (including unbudgeted spending), pace,
the previous period (the wire key is always present, `null` when absent), and
derived loan amortization schedules.

The debt window is explicit and presence-based. Plan analysis uses exactly the
selected period's `debt_payment` lines (summed per account); an ABSENT line
means the outstanding balance is due, while a PRESENT zero line means nothing
is due (zero loan due, zero payment, empty schedule). Workspace analysis sums
the current period's `debt_payment` commitments across every active plan and
falls back to the outstanding exactly once when no plan carries a line.
`Cash.LoanDue` and each loan row's `Payment` are fed by the same resolved map,
so they agree by construction; the former `max(amount)` across overlapping
periods is gone. The resolved payment is capped at `max(outstanding, 0)`, so an
over-commitment never pays past the debt and an overpaid loan (negative
outstanding) owes nothing. When a payment does not cover the month's interest,
the schedule is one honest row: true interest, no principal paid; principal is
negative by the shortfall (`principalMinor`), and the closing balance is
`opening + interest - payment` (negative amortization). The 600-row cap sets
`truncated` when the balance is still positive.

Workspace analysis returns current-month cash/income, workspace-contribution
expected vs actual, workspace savings funded/expected with progress percent, and
each active plan's current-period summary as ONE light aggregate (period,
expense/debt budget, spent, planned+confirmed savings sourced,
confirmed/expected targeting) — no per-plan full analysis, cash, income,
previous-period or loan recomputation. Plan rows carry
`plannedSavingsMinor` (and `debtCommitmentsMinor`) so `allocatedMinor` is
reconstructable. Category rows are ordered budgeted group first, then
unbudgeted, with highest spend first inside each group ("top categories").
Reads require `finance:analysis.read` or broad `finance:read` plus membership;
both routes are cms-only (`FinanceRouteCount=57`).

**Notifications are estate-generic (2026-11-27).** One row per user: a
plain-text title, a SANITIZED inline-HTML body (sanitized on write, and
again by the portal on render), a JSONB payload whose `url`, when
present, MUST be a same-origin path, and `expires_at` as the TTL. No
purge job yet — every read filters `expires_at > now()` and the admin
plane runs no worker (a janitor will be in-process or a CronJob). Reads
and mark-read are any authenticated user; the SEND door is PUBLIC but
gated by ONE shared token read from the environment (the manual
`lumen-notification-token` Secret, §5.6 family — NOT a config binding,
unmounted when unset), rate-limited, and audited without titles, bodies,
or tokens. In-process callers (tasks) use the Notifier seam and never
the HTTP door.

Rules:
- **Login throttle** (public-console era): per-IP + per-account exponential backoff on
  `POST /admin/session`, with structured-log audit of failures (no payloads, §9
  redaction). The edge rate-limit middleware (INFRA Phase 3) is the coarse first layer;
  this is the real gate.
- **JWT verification is pinned**: HS256 only, `exp`+`tv` always checked, `typ` asserted,
  key from `SESSION_JWT_SECRET` — a `None`/RS256-confusion token must fail at the
  library-config level, not at review time.
- **Drafts never leak to §1** — the read API returns published-only, always.
- Publish input is **raw Markdown with fences intact** (§3): the admin API validates
  grammar permissively (a broken fence publishes with a warning; the FE reveals source).
- Contract changes follow the same ritual as §1: one commit set, mirror updated.

## 9. Secrets-plane integration (Bao passthrough)

For the portal's env/secret management (mellon `/secrets`), lumen proxies a **minimal,
explicit** subset of OpenBao KV v2 — per `INFRA_ARCHITECTURE.md` §5.5:

- Identity: the `fzr-portal` AppRole, bound to worker CIDRs, TTL ≤ 1 h, re-login
  agent-side; **the secret-id lives only in lumen's env** (ESO-rendered from
  `bao-approle-credentials`, the §5.6 seed). Mellon never sees it.
- Exposed operations: list metadata (policy-scoped mounts/paths), read
  (`/v1/kv/data/<app>/<env>`, `?version=N`), version list (`/v1/kv/metadata/...`),
  CAS write (`PUT` with `cas`), create-if-absent (`cas=0` — onboarding seeds,
  never overwrites), and metadata PATCH (`custom_metadata` — the pin's home).
  Nothing else. No `sys/`, no unauthenticated paths, no destroy/delete surface
  (D5: app/env teardown stays an operator drill, not a UI button).
- **Control plane ([secrets-control-plane.md](https://github.com/kanatabi/omicron/blob/main/context-knowledge/decisions/secrets-control-plane.md), the vault decision record): apps are DATA.** Namespaces are
  opaque validated slugs (`^[a-z][a-z0-9-]{1,31}$`) — no allowlists, no
  per-app logic anywhere. Onboarding seeds the trio `dev/staging/production`
  (a DEFAULT, not a schema — add-env extends an app, seeded to the canonical
  key-set union). Every structural write **mirrors the key set to all sibling
  envs** (adds land empty, removes propagate, values are per-env and never
  clobbered); the mirror RECONCILES live sibling shapes, so an interrupted
  mirror is healed by the next save. Value-only edits bump no sibling at all.
- **Pins are intent, never routing (D1):** `pinned_version` lives in KV-v2
  `custom_metadata` — as a STRING, because the engine stores metadata as
  `map[string]string` (a numeric value answers 500; the metadata PATCH also
  demands `application/merge-patch+json`, which the Go SDK's Patch does not
  send — both truths came from the live battery). Reads always serve head;
  any version remains viewable (`?version=N`); unpin is RFC 7396 null-delete.
- Redaction: values never logged (structured logs redact by key); audit is **Bao's own
  audit devices** — lumen logs the *operation*, not the *payload*.
- **The correlation seam (2026-11-15):** every request carries a request-id (adopted
  from the caller's `X-Request-Id` or minted by chi's middleware); every log line down
  the stack prints it; the response echoes it; the queue's jobs carry it (metadata) plus
  their own job-id — the whole chain is one grep. Errors SPEAK: the catch-all's
  `http.unhandled`, the media S3 calls' `media.put.failed`, the deny reasons. Every
  incoming request also logs the ACCESS line (`http.access`: method, path, status,
  duration, the id — the query string never logs; the probes skip). The
  redaction rules are untouched (the ids are not payloads).
- The same client runs the CI drift check (§5.5) — one implementation, two consumers.
- **Dev plane == prod plane:** compose runs OpenBao itself (`ghcr.io/openbao/openbao`,
  pinned) — the KV-v2/AppRole battery (bootstrap, redaction proofs, CAS conflicts)
  executes against the production product, not a stand-in. History worth keeping:
  the first M6 run substituted `hashicorp/vault:1.19` because `docker.openbao.xyz`
  failed DNS from the dev box — **one unreachable registry is a data point, not a
  decision**; ghcr serves the real thing. The Go client (`hashicorp/vault/api`)
  speaks OpenBao's protocol as its documented compatibility contract.

## 10. Phase

P0 = §1 read API + §8 admin API (posts/photos/publish core) + §9 (basic secrets
management). The GitOps/infra tab (Argo status, vortex commit-writer) is **deferred** —
when it arrives it follows the same doctrine: lumen holds the token, writes go to *git*,
the cluster keeps taking orders only from Git.

> **Multi-user + setup wizard (2026-11-11, migration 0007).** users gains
> must_change, created_at — and the RBAC spine (2026-11-24, migration 0010)
> REPLACED the user roles with explicit SCOPES: users gains a surrogate
> UUID id (the relational key; username stays the unique login handle),
> the PORTAL-MANAGED scope catalog, and user_scopes. The estate bootstraps itself:
> while users is EMPTY, `GET /admin/setup` says unclaimed and
> `POST /admin/setup/register` TOFU-claims it (advisory-lock atomic insert,
> exactly one winner, 410 Gone forever after; the winner gets a session).
> Admins `POST /admin/users` with SERVER-GENERATED syllable temps (~50 bits,
> revealed once, argon2id-stored, never logged) granting EXACT scopes —
> the picker IS the grant; the scope CATALOG is portal-managed (users:manage
> add/list/delete, delete refusing while held). `must_change` users get 428
> Precondition Required on everything but whoami/change-password/logout —
> the lock is transport-level, not UI courtesy. Scopes/flag are read from
> the row per request; the MINT stamps the grant set (the spine ruling) and
> every scope mutation bumps token_version, so a demotion is immediate.
> `lumen user` CLI stays as headless recovery (bootstrap = full catalog).
>
> **The profile round (2026-11-29, migration 0016).** users gains
> `display_name` (backfilled = username; 1–80 chars — the future public
> byline once authoring lands) and optional `email` (lowercase, unique when
> set, private account contact — never published). `GET/PATCH /admin/profile`
> is self-service and auth-only (no scope — it is yourself); `whoami` carries
> `name` + `email` so the portal shell renders identity without a second read,
> and the admin-only users list gains both fields. Username remains the
> immutable login handle. 0016 is admin-plane only (0002's rule).

## 8b. Process roles — the split (owner ruling 2026-11-13)

One binary; `LUMEN_ROLE = "admin" | "cms"` (unset = legacy `"all"`, the dev
plane — documented in `env.yaml.sample`). Route registration is ONE table
(`internal/api/routes.go` `Matrix`) tagged by plane, and
`internal/api/routes_test.go` walks the built routers against it per role:
deployments cannot drift.

**ROLE admin** (`lumen-admin`, foundation plane) — the CONTROL PLANE:
`POST /admin/session` (the only mint), `POST /admin/session/verify` (new,
below), whoami/logout/password, users CRUD, the Bao relay, and the ENTIRE
TOFU wizard (the users table is admin's). Its database holds only the
users/session-lineage migrations (0002/0007 — the users block was cut out
of 0001, which is now cms-classified). No content routes, no queue, no
Meilisearch dial, no `/api` reads.

**ROLE cms** (`lumen-staging`/`lumen-production`) — the CONTENT + APP PLANE:
§1 `/api/*`, the admin content desks (posts/photos/tags/collections/media),
the native applications (tasks, finance), the index worker; `cmd/seed`
targets it. Authz: every desk request's
bearer is INTROSPECTED at the admin plane's verify door
(`internal/authz`, `LUMEN_ADMIN_URL`), cached 30 s keyed by token hash —
**revocation propagates ≤30 s** at the desk edge (TTL semantics stay §8).
Unreachable admin ⇒ **FAIL CLOSED 503** `{"error":"admin plane unreachable"}`.
The cms DB never carries a users table (fresh-schema test); it does not
bind `LUMEN_SESSION_JWT_SECRET` at all (config layer, tested).

**verify wire contract** (mellon/agents match verbatim):

```
POST {admin}/admin/session/verify
Authorization: Bearer <token>            (forwarded as-is; empty body)
200 {"username": string, "id": string, "scopes": string[], "mustChange": bool}
401 {"error": "invalid token"}           (bad signature/expiry/tv — revoked)
trust: ClusterIP-only path (lumen has no public ingress, INFRA §2); no
extra shared secret — the admin plane IS the auth authority.
```

Media keys gained `LUMEN_MEDIA_PREFIX` (applied once at upload; §5
composition base+prefix+key stays coherent) and the engine index uids
became config (`LUMEN_MEILI_INDEX_POSTS/_PHOTOS`, defaults unchanged);
`lumen config keys --role X` prints each role's bound env names from the
config layer itself.

## 11. Observability — metrics + timeouts (2026-11-15)

The observability machinery is ONE package (`internal/obs`) with ONE
vocabulary, serving on the **UNROUTED admin port** (`LUMEN_METRICS_PORT`,
default `9090`) on EVERY process shape — `server`, `worker`, `all`. The
no-sidecar contract holds: Traefik never routes it; the pod's
`prometheus.io/{scrape,port,path}` annotations opt the scrape in
(vortex carries them).

**Metric families** (all carry the static `service` label):

| family | labels | answers |
| :-- | :-- | :-- |
| `outbound_request_total` | dependency, operation, result | did every outside call succeed? `result` distinguishes `error` from `timeout` |
| `outbound_request_duration_seconds` | dependency, operation | how slow is each dep, at what percentile |
| `outbound_inflight` | dependency | who is hung RIGHT NOW |
| `http_request_total` / `http_request_duration_seconds` | method, route, status | the inbound RED pair, keyed on chi ROUTE TEMPLATES (never raw paths — flat cardinality); the probes skip |
| `queue_job_total` / `queue_job_duration_seconds` | kind, result | the queue's attempt outcomes (`done`\|`error`; river retries an error) |
| `db_pool_acquired` / `_idle` / `_max` / `_acquire_empty_total` | — | pool health; the empty counter is CUMULATIVE (pgx exposes no live waiter count) — rate it for saturation |

**Label doctrine:** the axes are `dependency` (which outside system),
`operation` (an ENUMERATED verb — never a slug, id, or query value),
`result` (`ok|error|timeout`). Cardinality is flat by construction;
`service` exists so cross-service panels are a `sum by` instead of
pod-name regexes.

**The outbound registry is ONE file** (`internal/obs/outbound.go`): every
dependency name (`meilisearch`, `cloudflare-r2`, `openbao`,
`lumen-admin`), every operation, and every timeout default. Adapters own
their instrumentation — `internal/{search,media,bao,authz}` wrap their
dials in `obs.Outbound(ctx, dep, op, fn)`, which bounds the wrapped call's
context (the hung-dependency-hangs-the-SSR class dies here), records the
RED series, and guarantees every failure SPEAKS one compact
`outbound.failed` line (dependency, operation, result, duration_ms, err,
request_id — read directly from chi; `httpx` imports `search`, so `obs`
stays cycle-free beneath it). A call that COMPLETES past its budget
classifies `ok` — the latency breach shows in the histogram; `timeout` is
for calls whose bounded ctx expired and surfaced `DeadlineExceeded`.

**Timeouts ride viper with FLAT underscore keys** (`timeout_meilisearch`,
`timeout_meilisearch_index_upsert`) — dotted keys cannot hold a
dep-default scalar and its op-override map at one YAML path. Precedence:
op override > dep default > in-code default; a MISSING or EMPTY env falls
to the default (viper's native `AllowEmptyEnv=false`). Config's bindings
are DERIVED from the registry (`obs.TimeoutKeys` + `obs.KeyPiece`) with a
parity guard test — a new op without a binding row fails `go test`, not
a silent no-op. Defaults mirror today's budgets where one existed (the
introspection client's 5 s carries over) and bound the rest (meili search
2 s / index.upsert 10 s / ensure 30 s; r2 put 30 s / dep 10 s; bao 5 s).

`env.yaml.sample` is now a LOADABLE template (secrets valueless, real dev
defaults elsewhere): `make config-init` copies it to `env.yaml`
copy-if-absent, and the `.gitignore` carries the plain `env.yaml` name
(the loadable copy is a value carrier the moment a dev fills it in; the
sample stays tracked — a guard test proves both via `git check-ignore`).
