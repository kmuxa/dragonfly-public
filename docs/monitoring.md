# Monitoring and feeds

The three pages are Home, Apps (`/apps`) and Platforms (`/platforms`).
Platforms stacks Dev → General → Media. Dev contains Hosting & Compute and Databases; General retains the other category headings. Media bookmarks remain below them. Search on all three pages indexes dashboard content as well as these rendered cards and deployment dependencies, and opens stable anchors in their containing tabs and lists. Status indicators are plain text; row Status actions and the Open Gatus toolbar link remain available. Deployment tooling and Slack alert delivery remain in place.

## Configuration and overrides

`config/monitoring.json` is the shared, non-secret inventory. It lists provider IDs/categories,
Live and Staging deployments, dependency mappings, Gatus names/groups, announcement pages and feeds.
Its deployments are examples (`example.com`, an API with its databases, a worker…), with no URLs, so they
show as Unconfigured and are never checked.

To list your own, copy it to `config/monitoring.local.json` and edit the copy. Git ignores that file,
`./install.sh --update` keeps it, and the image uses it instead of `monitoring.json` when it exists.
On a host that builds from your own fork (Render, Koyeb, Modal), edit `config/monitoring.json` there instead.
`MONITORING_CONFIG` can select another JSON file. Rebuild and restart after changing the inventory. Unknown JSON keys and duplicate IDs in an environment are rejected.

Never put private URLs or credentials in that file. Use `.env` or host secrets. For each provider ID:

| Variable | Purpose |
|---|---|
| `SVC_<ID>_URL` | Open/sign-in link; fallback HTTP reachability target |
| `SVC_<ID>_STATUS_URL` | Human-facing status link |
| `SVC_<ID>_STATUS_API` | Explicit measurement source; uses the configured adapter (JSON or HTML) and overrides its default source |
| `SVC_<ID>_LABEL`, `_ICON` | Optional presentation overrides |
| `SVC_<ID>_NEWS_RSS` | Replace the default feed with an RSS/Atom feed or adapter |
| `SVC_<ID>_NEWS_URL` | Replace the announcement-page link |

The default provider list is exactly the seven categories in `monitoring.json`. Optional legacy
`STATUS_BOARD=WISE,BITWARDEN` filters/reorders rows; omit it for the complete inventory.
An explicitly empty list shows no providers on the dashboard. Internal Gatus checks still use the complete non-news-only inventory and share the same cached measurements. Providers with `newsOnly: true` are excluded even from
explicit `STATUS_BOARD` selections, but retain their news feed and announcement links. Money shows
Wise; Everyday omits Gmail, which remains a news source. Supabase, MongoDB Atlas, AstraDB and Redis Cloud belong to Databases; the remaining Hosting
providers belong to Hosting & Compute. Both Dev categories span the page with horizontal service grids. Firebase Cloud Messaging (`FCM`) has its own card and product status link.
Removed Modal/Koyeb Hosting and Calendar/Slack Everyday
rows are absent; the Modal/Koyeb deployment tooling and mirror checks remain. Storage keeps account 0 only.

Each deployment names its own variables (`urlEnv`, `statusEnv`, `healthEnv`, `tokenEnv`); the examples
follow `DEPLOY_<LIVE|STAGING>_<ID>_URL`, `_STATUS_URL`, `_HEALTH_URL` and `_HEALTH_TOKEN`, with IDs
`EXAMPLE`, `BLOG`, `DOCS`, `SHOP`, `API`, `WORKER`, `NTFY`, `NATS`, plus Live `APP` and Staging `PREVIEW`, `DRAGONFLY`.
See `.env.example` for all parent keys.
Each deployment has an explicit `kind`: Websites appear first, followed by Backend. A backend with
`"featured": true` (the example API) appears under its own heading and spans the full width; the other
backends appear under Standalone and share three columns on desktop, two below 1024px, and one below 601px,
each with its dependencies directly beneath it. Dependency grids
show four cards at wide widths (1800px+), three on desktop, two below 1024px and one at 600px or less.
Staging NATS has only `DEPLOY_STAGING_NATS_*` keys, no default URL and no Live/legacy fallbacks.

Health tokens are sent as `Authorization: Bearer …`. Only configure trusted health endpoints.

A deployment's `url` is a public default that is checked without any variable; the examples leave it
empty, so they remain visible and Unknown until configured. Live and Staging use separate keys even
when their display labels match. Blank overrides explicitly disable defaults and fallbacks.

Optional dependency links use `DEPLOY_<ENV>_API_<DEPENDENCY>_URL` / `_STATUS_URL`, or
`DEPLOY_<ENV>_WORKER_MONGO_URL` / `_STATUS_URL`. The example API's dependency IDs are `MONGO`, `REDIS`, `MEILISEARCH`,
`NATS`, `SCYLLA`, `POSTGRES`, `FIREBASE`. With no child status link, a configured parent health URL is
labelled **Backend health**. Missing Open/Status links render as disabled text.

## Backend health mappings

The example API reads top-level fields `mongo`, `redis`, `meilisearch`, `nats`, `scylla`, `postgres` and
`firebase`. Missing fields are Unknown; no synthetic Firebase status is inferred.
The example worker reads `components.mongodb.status` for its MongoDB child; customize both to your actual shape.
Mappings are dotted object paths. Arrays and dotted literal keys are not supported.

For another backend shape, change the dependency metadata, for example:

```json
{
  "id": "mongo",
  "label": "MongoDB",
  "icon": "di:mongodb",
  "statusPath": "components.database.status",
  "latencyPath": "components.database.latencyMs",
  "states": { "ready": "ok", "slow": "minor", "failed": "major" },
  "urlEnv": "DEPLOY_STAGING_API_MONGO_URL",
  "statusEnv": "DEPLOY_STAGING_API_MONGO_STATUS_URL"
}
```

Without `states`, known values (case-insensitive) include `UP`/`ok`/`healthy`/`true`,
`degraded`/`warning`/`maintenance`, and `DOWN`/`error`/`failed`/`false`. Custom `states` keys are lowercase;
when supplied, unmatched values are Unknown. Output values are `ok`, `minor`, `major`, `down`, `unknown`.
Objects require a path to their scalar state. Null, absent or unrecognized values are Unknown.

Child latency appears only for a nonnegative numeric backend value at `latencyPath`, in milliseconds.
Empty mappings, missing values and failed health requests display **—**, including when the parent has a
measured HTTP latency. Reported zero milliseconds is valid. One health fetch supplies all siblings.
Timeouts, non-200 responses and malformed JSON make all children Unknown.

Gatus runs scheduled parent checks and alerts. The entrypoint generates a mode-0600 runtime inventory
in `/tmp/dragonfly-gatus/deployments.yml`, alongside the owned mirror configuration. Gatus
merges these files. Unconfigured deployments generate no check. Runtime files may contain resolved
private URLs; bearer credentials remain environment references. No runtime files enter the repository.

Default parent checks require HTTP 200 within three seconds, every two minutes. The example API adds
six `UP` health conditions through `gatusConditions` (Firebase is optional). When changing
health shapes/accepted values, also update that deployment's `gatusConditions`; these are Gatus condition
expressions, independent of display mappings. You can remove them to use the default HTTP-only check.
Keep `GATUS_SLACK_WEBHOOK_URL` configured to retain alerts (three failures, two recoveries).
`GATUS_ALERT_TYPE` (default `slack`) lists the Gatus providers these generated checks alert through,
comma-separated, such as `slack,telegram`; set but blank turns them off. `config/gatus.yml` configures both Slack and Telegram
(`TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID`); Gatus ignores a blank provider and drops its alerts.

## Others tab and server discovery

Apps shows Live, Staging and Dev as tabs. Dev lists every service on the server and every
Gatus check that is neither Live nor Staging, by Gatus group: the server's own group first
(`SERVER_NAME`), then other groups that discovered services name, then Dragonfly mirrors (Render,
Modal, Koyeb from `config/gatus.yml`), then any group of your own.

On a server ([recipe](../deploy/server/README.md)) the bridge discovers what runs there. It looks
again every 30 seconds, and straight away after a stop or start from the page:

- **Containers**, through the socket proxy (`DOCKER_PROXY_URL`): every running container, every
  container whose restart policy is `always`, `unless-stopped` or `on-failure`, and every container
  stopped from the dashboard. Finished one-off jobs are left out, and `svc.control=false` hides a
  container.
- **Service manifests**: `*.json` files in `SERVICES_DIR` that installers write and remove. The
  format is in the [server recipe](../deploy/server/README.md#service-manifests).
- **Host facts**: `FACTS_FILE`, written every minute by `dragonfly-facts.timer` on the host. It holds
  the state of every manifest `unit` and the answer of every loopback `healthUrl`, which the
  container can't reach.

The services of one Compose project share a card, and so do services whose `svc.parent` label or
manifest `parent` names another; a service with a manifest of its own has its own card. The main part
is the one named like the project, else the one called `web`, `app`, `frontend`, `server` or `api`.
[What a card shows](../deploy/server/README.md#what-a-card-shows) is in the server recipe.

Each service has at most one check, written to `server.yml` next to `deployments.yml`. The file is
rewritten only when its content changes, and Gatus reloads its config directory when that happens.

- A non-loopback `healthUrl` (manifest) or `svc.health` (label) gets a 2-minute `[STATUS] == 200` check.
- A unit or a loopback `healthUrl` is checked through the bridge's `/probe/host/<id>` every minute.
  The probe fails when the unit isn't `active`, the health URL doesn't answer 200, or the host facts
  are more than 3 minutes old.
- Any other container is checked through `/probe/container/<name>` every minute. It fails when the
  container isn't running or Docker reports it unhealthy.
- `INTERNET_CHECK` (default `1.1.1.1 example.com`) is a 5-minute `[DNS_RCODE] == NOERROR` check.

Checks alert through `SERVER_ALERT_TYPE` (default `telegram`), but only for services that are meant
to run all the time: containers with restart policy `always` or `unless-stopped`, and manifests with a
unit or a health URL. `svc.alert` (label) and `alert` (manifest) override this. A stopped container
that isn't meant to run all the time is shown as Off, with no check. An app whose main container has
`svc.stop-after` stops by itself after running that long, through the same path as its Stop button. A container stopped from
the dashboard has no check until it runs again. Open uses `svc.url` or the manifest's `url`, and
Status links to the Gatus endpoint. Checks of your own go in `GATUS_CUSTOM_DIR` (default
`config/gatus.d`), which no generator writes.

## Legacy deployment fallbacks

A deployment can name older variables to fall back on while you move to new names: `legacyURL` for its
Open URL, and `legacyHealth`, then `legacyHealthFallback`, for its health URL. An explicitly set new
variable wins, including an empty value. Fallbacks never cross environments.
Existing mirror defaults (`DF_RENDER_URL`, `DF_MODAL_URL`, `DF_KOYEB_URL`) and deploy scripts are retained.

## API, measurement sources and freshness

- `/status` keeps `name`, `label`, `iconUrl`, `signin`, `status`, `state`, `description`, `latencyMs`.
  It adds `category`, `measurementSource`, `measurementUrl`, `measuredAt`, `fresh`, `latencyAvailable`, `statusLabel`. `measurementUrl` identifies the actual source after redirects, omitting credentials, query and fragment. Failed checks retain a check timestamp and useful failure reason, and remain Unknown for explicit provider adapters. `fresh` describes check age, independently of healthy state.
  The provider cache remains five minutes. `latencyMs=0` is meaningful only with `latencyAvailable=true`.
- `/deployments` returns `environments[]`, each with `id`, `label`, `services[]` and nested `dependencies[]`.
  The last environment is `others`: its services have `kind: check` and a `group`, its `groups[]`
  give the section order, and `measurementSource: none` marks a service without a check.
  Each service includes `kind` (`website` or `backend`); omitted configuration defaults to `website`. Configured websites also return `gatusUrl`, used by the Status action. It uses Gatus’s returned endpoint key, or its pinned v5.37.0 normalization before the first result. Live and Staging keys remain distinct. Open still targets the website; unconfigured checks keep their setup explanation. A deployment's `icon` is an icon name (`mdi:`, `si:`, `di:`, `sh:`) or an image URL.
  It combines matching Gatus name/group results with a fresh backend health response. Its cache is one minute.
  `GATUS_API_URL` defaults to `http://127.0.0.1:8082/api/v1/endpoints/statuses`.
- Both responses report `cachedAt` and `cacheSeconds`. Measurement timestamps identify when checks ran.
  Gatus results older than five minutes become Unknown/stale. Missing Gatus results remain Unknown.
  A current backend response can still supply health/dependencies when Gatus is unavailable.
- `/status/providers/{ID}` returns a single normalized provider result on loopback only, even if omitted by `STATUS_BOARD`. External provider Gatus checks have been removed; Platforms still consumes normalized provider status. The gateway does not route to this private API.
- Provider `statusFormat: statuspage` parses `status.indicator`. Explicit JSON endpoints also support
  recognized Instatus `page.status` and known `status` string values. Unsupported formats stay Unknown.
- `statusFormat: reachability` uses only HTTP reachability. A successful status website check never proves
  service operation. Sign-in HTTP 2xx can show OK, explicitly labelled as reachability only. HTTP 4xx is
  Unknown. Status website HTTP 5xx and network failures also leave health Unknown; sign-in reachability failures are labelled Error. Request latency measures that URL, not the whole provider.
- Parent latency measures a scheduled Gatus HTTP check or the backend health request. Dependency latency
  always comes from the backend. The dashboard shows OK, Degraded, Down or Unknown beside a coloured dot,
  and for your own checks why one failed (`reason`), such as "HTTP 403" or "address not found".

All bridge API (`7801`), gateway (`7802`), Gatus (`8082`) and Glance (`8080`) listeners remain on loopback. Google authentication and secure production cookies
remain unchanged; only oauth2-proxy is exposed. It targets the gateway, which strips `/gatus` for
Gatus requests and sends dashboard routes to Glance. The selective `/api/home/snapshots` route validates the Glance session against its `/home` page shell before returning cached Todo/GSE data and the greeting row; it does not forward browser requests to the private bridge listener.
The pinned frontend is built for `/gatus/`, including assets, API calls, badge images, charts,
manifest and router navigation. All checks on Apps requires Google login; the dashboard also
retains Glance's password lock.

Apps updates deployment content in place every minute and Platforms every five minutes while visible, skips overlapping requests,
and resumes when a hidden tab becomes visible. Failed refreshes keep the previous measurements and
show an explicit notice. No page waits for a slow source: the bridge answers with its last measurements and
measures again behind the answer (`bridge/lastgood.go`), sharing one refresh between everyone who asks; the page
then marks itself `data-df-refreshing` and asks again within seconds. Nothing is measured unless a page or a check
asks, so this makes no extra requests. Home and any page of your own work the same way in the gateway
(`bridge/pagecopy.go`): the last copy Glance made is shown at once, to signed-in readers only, and
`home-refresh.js` swaps in the widgets that changed. Copies are kept in memory, so the first view after a
restart waits for the feeds once. The gateway also compresses pages, scripts and styles. Parts you unfolded stay unfolded. Configured entries without results say
Waiting for the first check, and old results say Stale.
The bridge draws Home's first row, the Apps cards and the Platforms tiles (`bridge/ui/`, served to Glance
from `/ui/` on the private port and escaped by Go's `html/template`). It reads the machine's CPU, memory,
disk and temperature from `/proc` and `/sys`, which show the whole machine from inside a container; on a
cloud host that is the surrounding virtual machine. The charts are an hour of one-minute samples that it
keeps itself.

See the [standalone Compose recipe](../deploy/gatus/README.md) for persistent storage, resource limits,
SSH-tunnel access and backups. No host is selected or provisioned, and no remote switch is performed.

## Social and provider news

Set any of `SOCIAL_SAM_ALTMAN_RSS`, `SOCIAL_OPENAI_RSS`, `SOCIAL_ANTHROPIC_RSS`, `SOCIAL_DEEPMIND_RSS`,
`SOCIAL_HUGGINGFACE_RSS` to a trusted RSS/Atom adapter for the corresponding X account. The bridge never
calls X or a feed URL when unset. Each unconfigured source shows its own setup hint and account link.
These variables can also point to the author's official RSS feed if you prefer blog updates.

Home retains Social · AI voices, backed by `/social` and capped at ten items. The Service news and News/Hacker News groups were removed. The private `/news` API remains available for provider metadata consumers and keeps its 25-item cap.
The bridge normalizes RSS/Atom, sorts by publication time and caches for three hours; Social collapses after eight items. Missing dates say publication time unavailable.
Empty/failed feeds retain announcement links and setup hints under **Sources & feed setup**.
Each remaining topic RSS widget merges its existing subscriptions with topic-filtered Hacker News RSS and caps the combined list at ten. AI/Code/Tech/Business/Education use title keywords; Jobs uses the hiring feed. Existing cache durations and video subscriptions/limits remain.

Default feeds were checked for HTTP success and valid RSS/Atom on 2026-10-09:

| Providers | Verified feed |
|---|---|
| Bitwarden | https://bitwarden.com/blog/feed.xml |
| ChatGPT, Codex | https://openai.com/news/rss.xml |
| Filen | https://filen.io/hub/rss/ |
| Gmail, Google Drive | https://workspaceupdates.googleblog.com/feeds/posts/default?alt=rss |
| Vercel | https://vercel.com/atom |
| Azure | https://azure.microsoft.com/en-us/blog/feed/ |
| GitHub | https://github.blog/changelog/feed/ |
| Cloudflare | https://blog.cloudflare.com/rss/ |
| Firebase | https://firebase.blog/rss.xml |
| Supabase | https://supabase.com/rss.xml |
| MongoDB Atlas | https://www.mongodb.com/blog/rss |
| Redis Cloud | https://redis.io/blog/feed/ |
| Twilio | https://www.twilio.com/en-us/blog/feed |

These include provider-wide blog feeds where no narrower product feed was verified. OpenAI is shared
by ChatGPT and Codex; duplicate article URLs are shown once. The other providers have announcement links
and optional `SVC_<ID>_NEWS_RSS` replacements; an absent default means no feed was verified, not that the
provider can never offer one. Filen's old blog feed returned HTML; its current Hub advertises the verified RSS replacement used here.
Guessed Wise/Render/Todoist RSS URLs returned 404, so they are not requested by default. Spaceship's
status link remains disabled because no official status page was verified; you can supply an override.

Provider fixtures in `bridge/testdata/status-*.json` capture Statuspage contracts. Additional adapter cases in `bridge/testdata/providers/cases.json` cover operational, degraded, outage, maintenance, resolution, malformed and missing evidence without live network dependencies. `DRAGONFLY_LIVE_STATUS=1 go test -run TestLiveProviderAdapters -v` opts into public smoke checks.

## Provider adapters

`adapter` metadata selects a parser; optional `product` filters Firebase incidents. Existing label, icon, sign-in, status-link and source environment overrides remain supported. Public requests use a separate 12-second client, four workers, an 8 MiB body limit and five-minute result caching. Shared source requests are deduplicated within each refresh. Backend health retains its separate three-second client and 2 MiB limit. HTML is parsed as a tree without running JavaScript; historical sections and templates cannot establish current health.

| Provider / adapter | Measurement source and interpretation |
|---|---|
| Redis / `redis` | [FireHydrant payload](https://status.redis.io/data/payload.json): unresolved incidents and affected component conditions. Resolved incidents and future maintenance are excluded. |
| Azure / `azure` | [Official current-impact section](https://azure.status.microsoft/en-gb/status): explicit no-event message means “No active public events.” Linked RSS supplements current-event details; feed history cannot set health. |
| Firebase / `firebase` | [Incidents JSON](https://status.firebase.google.com/incidents.json): active incidents by impact, excluding resolution and AVAILABLE updates. |
| Cloud Messaging / `firebase` | Same feed, filtered to product ID `K2T198LhzrR5kLU8hmkk`; links to the [product dashboard](https://status.firebase.google.com/cloud-messaging/). Configure `SVC_FCM_URL`, `_STATUS_URL`, `_STATUS_API`, `_LABEL`, `_ICON` as needed. |
| AstraDB / `astra` | [Status JSON](https://status.astra.datastax.com/api/v2/status.json), then `/api/v2/summary.json`, then the current HTML `page-status` banner. Fallback results retain prior failure diagnostics. |
| Filen / `filen` | [Better Stack page](https://status.filen.io/): overall overview banner and current section status badges. |
| Bitwarden / `bitwarden` | [Hund page](https://status.bitwarden.com/): current `state-bar`, including operational, degraded, maintenance and outage. |
| Zoho Mail / `zoho` | [Configured regional redirect](https://status.zoho.com): current Mail/POP/IMAP/SMTP component rows only, excluding other products and history. |

## Themes

The picker at the top right offers six themes and remembers your choice in a cookie:

| Theme | Key | Look |
|---|---|---|
| Wolf | `default` | near-black with the wolf photo; ice blue accent |
| Midnight | `default-dark` | deep blue, a clear night sky; blue accent |
| Aurora | `aurora` | dark green, northern lights; mint accent |
| Dusk | `dusk` | plum, a violet sunset; pink accent |
| Daylight | `default-light` | white panels over misty mountains; blue accent |
| Paper | `paper` | warm paper, no photo; rust accent |

Themes that no longer exist fall back to Wolf. `config/glance.yml` holds the few colours Glance needs for
its picker; the full palettes are the colour roles at the top of `assets/dragonfly.css`, and everything on
every page uses those roles. To change or add a theme, edit both, name it beside the picker rules, and
check that text keeps a contrast of 4.5:1 on its panel over the brightest part of the photo.
Status words accompany coloured dots, and keyboard focus has a visible outline. Bump the `?v=` of a
changed CSS or JS file in `config/glance.yml`.

Glance configuration follows the pinned [v0.8.6 RSS documentation](https://github.com/glanceapp/glance/blob/v0.8.6/docs/configuration.md#rss)
[extension widgets](https://github.com/glanceapp/glance/blob/v0.8.6/docs/extensions.md)
and [custom API templates](https://github.com/glanceapp/glance/blob/v0.8.6/docs/custom-api.md).
Gatus [v5.37.0 configuration merging](https://github.com/TwiN/gatus/blob/v5.37.0/README.md#configuration)
and result DTOs determine the scheduled status parser (duration is nanoseconds, converted to milliseconds).
