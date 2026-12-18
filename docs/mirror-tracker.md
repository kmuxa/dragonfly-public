# Mirror tracker — design (future project)

**Goal.** Add one link (or a title). The system finds every copy across the sources you use, fills in
metadata, keeps checking which copies still work, and always plays the best one, falling back if it dies.
Search covers all sources at once; one tap adds a result to a collection or playlist.

No existing tool does this across Telegram + YouTube + torrents + Drive + MEGA + Degoo + Filen. The closest
are Stremio add-ons (torrent/debrid/Drive only) and the *arr stack (torrent/usenet, download-first). This is
a separate Go service, a few weeks of evenings. It needs the media VM.

## Shape
```
┌ sources ─────────┐    ┌ core (Go, SQLite) ───────────────┐    ┌ players ───────────────┐
│ telegram (MTProto)│    │ items · mirrors · health · meta  │    │ Stremio add-on (HTTP)  │
│ youtube (yt-dlp)  │ →  │ resolver: pick best live mirror  │ →  │ Jellyfin .strm folder  │
│ torrent (Jackett) │    │ search API · collections API     │    │ Navidrome playlists    │
│ gdrive · mega     │    │ scheduler: re-check, re-scrape   │    │ Dragonfly widget       │
│ filen · degoo     │    └──────────────────────────────────┘    └────────────────────────┘
└──────────────────┘
```

## Data
- **item**: id, kind (movie/show/episode/track/album/doc), title, year, tmdb/musicbrainz id, poster, tags.
- **mirror**: item_id, source, url/ref, quality (res, codec, size, bitrate), seeders, last_ok, latency,
  fails_in_row, score.
- **collection**: id, name, kind; **collection_item** ordered.
- SQLite with FTS5 for search. Single file, trivially backed up.

## Flow
1. **Add** (`POST /items` with a URL or title). Detect the source from the URL, pull its own metadata, then
   resolve against TMDB / MusicBrainz for canonical ids and artwork.
2. **Fan-out**: every source adapter searches for the canonical title + year; each hit becomes a mirror.
   Adapters are independent and rate-limited; a failing adapter never blocks the others.
3. **Health**: a scheduler re-checks mirrors (HEAD/Range request, torrent seeders, Telegram file validity)
   on a backoff: every 10 min when fresh, daily when stable, drop after N failures. Score = quality × liveness
   × source preference.
4. **Play**: `/play/{item}` 302s to the best mirror as a plain HTTP URL. Torrent mirrors go through
   TorrServer; Telegram through a streaming proxy that reads the file via MTProto in chunks; Drive/MEGA/
   Filen/Degoo through their direct-link APIs (MEGA and Filen need client-side decryption, so they get a
   small proxy too). If playback fails, the player retries `/play` and gets the next mirror.
5. **Search** (`GET /search?q=`): FTS over local items + live fan-out to adapters; results carry an
   "add to collection" action.

## Source adapters (effort)
| Source | Library | Notes | Effort |
|---|---|---|---|
| Torrent | Jackett/Prowlarr API + TorrServer | Easiest; many indexers | S |
| YouTube / YT Music | yt-dlp (`-g` for direct URLs) | URLs expire ~6h → resolve at play time | S |
| Google Drive | Drive API, service account on shared folders | Direct download needs auth header → proxy | M |
| Telegram channel | gotd/td (MTProto) user session | Must join channel; stream via proxy | M |
| MEGA | megatools / go-mega | Client-side AES → proxy decrypts | M |
| Filen | Filen SDK (TS; no Go SDK) | Sidecar in Node *or* wait for Go SDK | M–L |
| Degoo | No public API | Reverse-engineered GraphQL; fragile | L |

## Phases
1. Core + torrent + YouTube + Stremio add-on + Dragonfly "recently added" widget. Usable in ~2 weeks.
2. Drive + Telegram + Jellyfin `.strm` export + collections/playlists UI (or Jellyseerr-style requests).
3. MEGA / Filen / Degoo proxies; Navidrome playlist sync; auto re-scrape when a mirror count drops.

## Open questions
- Legal exposure is yours per source; the tracker is content-neutral but a public indexer isn't.
- Telegram and Drive sessions are personal credentials on a server: keep them in the VM's secret store, not
  in Dragonfly's `.env`.
- Where collections live: here (SQLite) and pushed to Jellyfin/Navidrome, or the other way round. Pushing
  from here keeps one source of truth.
