# Monitoring and feeds

The three pages are Home, Muxaase and Third Parties (`/services`). Engine Room was removed.
Third Parties stacks Dev → General → Media. Dev contains Hosting & Compute and Databases; General retains the other category headings. Media bookmarks remain below them. Search on all three pages indexes dashboard content as well as these rendered cards and deployment dependencies, and opens stable anchors in their containing tabs and lists. Status indicators are plain text; row Status actions and the Open Gatus toolbar link remain available. Deployment tooling and Slack alert delivery remain in place.

## Configuration and overrides

`config/monitoring.json` is the shared, non-secret inventory. It lists provider IDs/categories,
Live and Staging deployments, dependency mappings, Gatus names/groups, announcement pages and feeds.
`MONITORING_CONFIG` can select another JSON file (container default `/app/config/monitoring.json`).
Restart after changing this file. Unknown JSON keys and duplicate IDs in an environment are rejected.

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
only Wise; Everyday omits Gmail. ABSA, Fidelity, Black Star, IC Wealth, MTN MoMo and Gmail remain news
sources. Supabase, MongoDB Atlas, AstraDB and Redis Cloud belong to Databases; the remaining Hosting
providers belong to Hosting & Compute. Both Dev categories span the page with horizontal service grids. Firebase Cloud Messaging (`FCM`) has its own card and product status link.
Removed Modal/Koyeb Hosting and Calendar/Slack Everyday
rows are absent; the Modal/Koyeb deployment tooling and mirror checks remain. Storage keeps account 0 only.

Deployment variables use `DEPLOY_<LIVE|STAGING>_<ID>_URL`, `_STATUS_URL`, `_HEALTH_URL` and `_HEALTH_TOKEN`.
IDs include `MUXAASE`, `VECCEL`, `VICS`, `SPREADAOT`, `SPREADAOT_API`, `GONGGONG`, `NTFY`, plus Live
`BOOOMMN` and Staging `SPREADAOT_DEV`, `DRAGONFLY`; `NATS` exists in both environments. See `.env.example` for all parent keys.
Each deployment has an explicit `kind`: Websites appear first, followed by Backend. Spreadaot API spans the full width; Gonggong, ntfy and NATS share three columns on desktop, two below 1024px, and one below 601px. Gonggong’s MongoDB remains directly beneath it.
Spreadaot API, gonggong.dev, ntfy.dev and NATS are Backend. Dragonfly is a Website. Dependency grids
show four cards at wide widths (1800px+), three on desktop, two below 1024px and one at 600px or less.
Staging NATS has only `DEPLOY_STAGING_NATS_*` keys, no default URL and no Live/legacy fallbacks.

Health tokens are sent as `Authorization: Bearer …`. Only configure trusted health endpoints.

The literal domains requested for the initial inventory are the public defaults, including the unusual
`veccel.vercel.org` and `vics.edu.gh.vercel.com`; override them if their actual deployment URLs differ.
Ambiguous labels (`spreadaot.api`, `spreadaot.dev`, `gonggong.dev`, `ntfy.dev`, NATS and Dragonfly)
have no inferred URL. They remain visible and Unknown until configured. Live and Staging use separate
keys even when their display labels match. Blank overrides explicitly disable defaults and fallbacks.

Optional dependency links use `DEPLOY_<ENV>_SPREADAOT_API_<DEPENDENCY>_URL` / `_STATUS_URL`, or
`DEPLOY_<ENV>_GONGGONG_MONGO_URL` / `_STATUS_URL`. Dependency IDs are `MONGO`, `REDIS`, `MEILISEARCH`,
`NATS`, `SCYLLA`, `POSTGRES`, `FIREBASE`. With no child status link, a configured parent health URL is
labelled **Backend health**. Missing Open/Status links render as disabled text.

## Backend health mappings

Spreadaot API defaults to its existing top-level fields `mongo`, `redis`, `meilisearch`, `nats`, `scylla`,
`postgres`, and adds `firebase`. Missing fields are Unknown; no synthetic Firebase status is inferred.
Gonggong defaults to `components.mongodb.status` for its MongoDB child; customize it to your actual shape.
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
  "urlEnv": "DEPLOY_STAGING_SPREADAOT_API_MONGO_URL",
  "statusEnv": "DEPLOY_STAGING_SPREADAOT_API_MONGO_STATUS_URL"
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

Default parent checks require HTTP 200 within three seconds, every two minutes. Spreadaot API preserves
its six existing `UP` health conditions through `gatusConditions` (Firebase is optional). When changing
health shapes/accepted values, also update that deployment's `gatusConditions`; these are Gatus condition
expressions, independent of display mappings. You can remove them to use the default HTTP-only check.
Keep `GATUS_SLACK_WEBHOOK_URL` configured to retain alerts (three failures, two recoveries).
`GATUS_ALERT_TYPE` (default `slack`) lists the Gatus providers these generated checks alert through,
comma-separated, such as `slack,telegram`; set but blank turns them off. `config/gatus.yml` configures both Slack and Telegram
(`TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID`); Gatus ignores a blank provider and drops its alerts.

## Others tab and server discovery

Muxaase shows Live, Staging and Others as tabs below the Open Gatus toolbar. Others lists every
Gatus check that is neither Live nor Staging, grouped by Gatus group: the server's own group first
(`SERVER_NAME`), then other groups that discovered services name, then Dragonfly mirrors (Render,
Modal, Koyeb from `config/gatus.yml`), then any group of your own.

On a server ([recipe](../deploy/server/README.md)) the bridge discovers what runs there. It looks
again every 30 seconds, and straight away after a stop or start from Top consumers:

- **Containers**, through the socket proxy (`DOCKER_PROXY_URL`): every running container, every
  container whose restart policy is `always`, `unless-stopped` or `on-failure`, and every container
  stopped from the dashboard. Finished one-off jobs are left out, and `svc.control=false` hides a
  container.
- **Service manifests**: `*.json` files in `SERVICES_DIR` that installers write and remove. The
  format is in the [server recipe](../deploy/server/README.md#service-manifests).
- **Host facts**: `FACTS_FILE`, written every minute by `dragonfly-facts.timer` on the host. It holds
  the state of every manifest `unit` and the answer of every loopback `healthUrl`, which the
  container can't reach.

Each row has at most one check, written to `server.yml` next to `deployments.yml`. The file is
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
that isn't meant to run all the time is shown as stopped, with no check. A container stopped from
the dashboard has no check until it runs again. Open uses `svc.url` or the manifest's `url`, and
Status links to the Gatus endpoint. Checks of your own go in `GATUS_CUSTOM_DIR` (default
`config/gatus.d`), which no generator writes.

## Legacy deployment fallback table

An explicitly set new variable wins, including an empty value. Fallbacks never cross environments.

| New target | Legacy fallback |
|---|---|
| Staging Spreadaot dev Open URL | `ENV_SAOT_DEV_WEB_URL` |
| Staging Spreadaot API health | `ENV_SAOT_DEV_API_URL`, then `ENV_STAGE_API_URL` if unset |
| Staging Gonggong health | `ENV_GG_DEV_API_URL` |
| Staging ntfy Open/check URL | `ENV_GG_DEV_NTFY_URL` |
| Live Spreadaot API health | `ENV_PROD_API_URL` |

`ENV_SAOT_DEV_NATS_URL`, `ENV_SAOT_DEV_MEILI_URL` no longer create standalone metrics/checks; use the
nested health mappings and optional child links. `ENV_GRA_DEV_API_URL`, Local and GRA links were removed.
Existing mirror defaults (`DF_RENDER_URL`, `DF_MODAL_URL`, `DF_KOYEB_URL`) and deploy scripts are retained.

## API, measurement sources and freshness

- `/status` keeps `name`, `label`, `iconUrl`, `signin`, `status`, `state`, `description`, `latencyMs`.
  It adds `category`, `measurementSource`, `measurementUrl`, `measuredAt`, `fresh`, `latencyAvailable`, `statusLabel`. `measurementUrl` identifies the actual source after redirects, omitting credentials, query and fragment. Failed checks retain a check timestamp and useful failure reason, and remain Unknown for explicit provider adapters. `fresh` describes check age, independently of healthy state.
  The provider cache remains five minutes. `latencyMs=0` is meaningful only with `latencyAvailable=true`.
- `/deployments` returns `environments[]`, each with `id`, `label`, `services[]` and nested `dependencies[]`.
  The last environment is `others`: its services have `kind: check` and a `group`, its `groups[]`
  give the section order, and `measurementSource: none` marks a service without a check.
  Each service includes `kind` (`website` or `backend`); omitted configuration defaults to `website`. Configured websites also return `gatusUrl`, used by the Status action. It uses Gatus’s returned endpoint key, or its pinned v5.37.0 normalization before the first result. Live and Staging keys remain distinct. Open still targets the website; unconfigured checks keep their setup explanation. Muxaase and Veccel use local official SVG favicons from `muxaase.com/favicon.svg` and `veccel.org/favicon.svg`, including Staging.
  It combines matching Gatus name/group results with a fresh backend health response. Its cache is one minute.
  `GATUS_API_URL` defaults to `http://127.0.0.1:8082/api/v1/endpoints/statuses`.
- Both responses report `cachedAt` and `cacheSeconds`. Measurement timestamps identify when checks ran.
  Gatus results older than five minutes become Unknown/stale. Missing Gatus results remain Unknown.
  A current backend response can still supply health/dependencies when Gatus is unavailable.
- `/status/providers/{ID}` returns a single normalized provider result on loopback only, even if omitted by `STATUS_BOARD`. External provider Gatus checks have been removed; Third Parties still consumes normalized provider status. The gateway does not route to this private API.
- Provider `statusFormat: statuspage` parses `status.indicator`. Explicit JSON endpoints also support
  recognized Instatus `page.status` and known `status` string values. Unsupported formats stay Unknown.
- `statusFormat: reachability` uses only HTTP reachability. A successful status website check never proves
  service operation. Sign-in HTTP 2xx can show OK, explicitly labelled as reachability only. HTTP 4xx is
  Unknown. Status website HTTP 5xx and network failures also leave health Unknown; sign-in reachability failures are labelled Error. Request latency measures that URL, not the whole provider.
- Parent latency measures a scheduled Gatus HTTP check or the backend health request. Dependency latency
  always comes from the backend. The dashboard uses 🟢 OK, 🟡 Degraded, 🔴 Error and ⚪ Unknown.

All bridge API (`7801`), gateway (`7802`), Gatus (`8082`) and Glance (`8080`) listeners remain on loopback. Google authentication and secure production cookies
remain unchanged; only oauth2-proxy is exposed. It targets the gateway, which strips `/gatus` for
Gatus requests and sends dashboard routes to Glance. The selective `/api/home/snapshots` route validates the Glance session against its `/home` page shell before returning cached Todo/GSE data; it does not forward browser requests to the private bridge listener.
The pinned frontend is built for `/gatus/`, including assets, API calls, badge images, charts,
manifest and router navigation. Open Gatus on Muxaase requires Google login; the dashboard also
retains Glance's password lock. Sigina's separate UI remains at http://localhost:8881.

Muxaase updates deployment content in place every minute and Third Parties every five minutes while visible, skips overlapping requests,
and resumes when a hidden tab becomes visible. Failed refreshes keep the previous measurements and
show an explicit notice. Last checked is measurement age, not cache age; Gatus is the measurement
source. Configured entries without results say Awaiting first check, and old results say Stale.
Home's built-in local server-stats widget labels CPU, memory and root disk as runtime-visible values;
these can describe the surrounding VM rather than container resource limits. The default Sigina appearance uses the clear, fixed, centred wolf photo with Slate text and translucent panels; the three gallery presets use solid backgrounds. Open Gatus sits at the right edge; its explanation is a tooltip on hover and keyboard focus, connected by `aria-describedby`.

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

Glance's native picker and theme cookie retain selections across navigation and refresh. Sigina is
the default and a named preset: clear wolf photo, pale Slate text and lightly translucent panels,
without a full-page overlay, gradient or blur. Teal City, Catppuccin Macchiato and Tucan use the exact
[Glance gallery palettes](https://github.com/glanceapp/glance/blob/main/docs/themes.md), solid
backgrounds and normal panels. Custom accents follow the selected primary color. All seven removed
custom presets fall back to the Sigina default; native dark/light choices remain available.
Changed CSS/JS asset URLs are versioned. Status words accompany colored indicators and keyboard
focus has a visible outline.

Glance configuration follows the pinned [v0.8.6 RSS documentation](https://github.com/glanceapp/glance/blob/v0.8.6/docs/configuration.md#rss)
and [custom API templates](https://github.com/glanceapp/glance/blob/v0.8.6/docs/custom-api.md).
Gatus [v5.37.0 configuration merging](https://github.com/TwiN/gatus/blob/v5.37.0/README.md#configuration)
and result DTOs determine the scheduled status parser (duration is nanoseconds, converted to milliseconds).
