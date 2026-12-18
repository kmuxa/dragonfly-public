# Home integrations and diagnostics

Home reads Todoist and GSE from the bridge on loopback at `127.0.0.1:7801`.
Upstream requests run asynchronously. A Glance render receives the current snapshot immediately,
including a loading notice on first use. Tokens never enter browser requests or snapshot JSON.

`GET /todo` uses Todoist API v1 `GET /tasks?limit=100`, follows `next_cursor` until exhausted,
and deduplicates task IDs. It includes every incomplete task, with or without a due date, preserving
descriptions, priorities and due data. A full retrieval has a one-minute total deadline and each
request a 15-second deadline. Repeated/invalid cursors, malformed data or failed later pages are
explicitly incomplete. A failure keeps the previous complete task list when one exists; otherwise
partial tasks remain visible with the incomplete notice. Only a successful, empty retrieval says
**No incomplete tasks**. Successful Todo snapshots refresh in the background every five minutes; reads also trigger due refreshes.

| Todo state | Meaning / next step |
|---|---|
| `unconfigured` | Set `TODOIST_TOKEN` in the host's secret environment, then restart. |
| `loading` | First background retrieval is in progress. |
| `auth-error` | Todoist rejected credentials with 401/403; check or replace the token. |
| `incomplete` | Pagination failed or returned invalid data. Displayed tasks are not a complete current list. |
| `unavailable` | First request failed, timed out, was rate limited, or returned invalid data. |
| `ready` | The complete current incomplete-task list was fetched, including a genuinely empty list. |

`GET /markets/gse` fetches Kwayisi's public `/apis/gse/live` using its own **30-second** HTTP client.
Successful snapshots are reused for **30 minutes**. Errors retain the previous quotes and original
`measuredAt`, set `stale: true`, and include a readable diagnostic. Without a successful snapshot,
loading/unavailable states show no invented quotes. Failed retrievals retry on demand after five
minutes. A five-minute background tick also checks due snapshots. `GSE_SYMBOLS` selects which returned equities Home displays; the snapshot itself retains all
quotes. Snapshot time is retrieval time, not an exchange trade timestamp; quotes are labelled delayed.

The browser's five-minute visible-Home refresh calls `GET /api/home/snapshots` through oauth2-proxy.
The gateway also validates the Glance password session against its lightweight `/home` page shell.
Only the Todo/GSE interiors are replaced. Other widgets are not refetched; search input, native tabs,
expanded task lists and scroll position survive. The search index is rebuilt for new tasks/quotes.
Hidden pages and overlapping requests skip refresh. The first loading render gets one additional
refresh after 35 seconds. Refresh failures retain both interiors with an explicit notice.

For server-side inspection, exec into the running dashboard container and request loopback:

```sh
wget -qO- http://127.0.0.1:7801/todo
wget -qO- http://127.0.0.1:7801/markets/gse
```

Inspect `state`, `notice`, `measuredAt`, `stale` and the item count. Todo output contains private tasks:
do not paste it into public logs or tickets. The bridge emits no token or upstream response body in
its notices. Snapshot data is in memory and starts empty after a container restart.

Local Kwayisi success does not demonstrate Render connectivity. After deploying, verify authenticated
Home on Render: Sigina has a clear wolf image, Todo includes tasks outside today/overdue and tasks
without due dates, and GSE shows either quotes with a snapshot timestamp or an accurate availability
notice. If no deployment was performed, report this check as pending.

Contracts: [Todoist API v1](https://developer.todoist.com/api/v1/),
[Hacker News RSS title search](https://hnrss.github.io/), and
[Glance theme gallery](https://github.com/glanceapp/glance/blob/main/docs/themes.md).
