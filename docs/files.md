# Dragonfly Files: phone backup and every cloud account in one place

An optional part of Dragonfly on a server of your own. Turn it on with `./install.sh --files`.

- **Phone backup over Wi‑Fi.** Your Android phone uploads the camera's photos and videos, plus
  anything you choose to keep, to free cloud accounts, and nothing from social media or downloads.
  It runs every hour while on Wi‑Fi and removes files from the phone only once they are safe.
- **Two copies.** Your accounts form two groups. Group A, *the library*, is where the phone
  uploads. Group B, *the mirror*, gets a copy of the library every night.
- **Keep what matters.** Send things to Dragonfly's Telegram bot, or share them to Termux on the
  phone. They are filed by type and month, and a WhatsApp chat export becomes a page you can read.
- **One file manager.** Apps › Dev › Files › *Open file manager* shows every account in one tree,
  with search, previews and video streaming, behind your Google login.
- **Accounts kept alive.** Once a month every account is signed in to, a test file is written and
  read back, the mirror is compared with the library, and you get a Telegram summary with a
  reminder to sign in on the web where a provider needs that.

Everything is free and open source: [rclone](https://rclone.org) moves the files,
[OpenList](https://github.com/OpenListTeam/OpenList) is the file manager, and Termux runs the phone
side. **No files are stored on the server.** It keeps only status and the search index, so a
small disk is fine.

## Contents

1. [How it fits together](#how-it-fits-together)
2. [Choosing accounts](#choosing-accounts)
3. [Set it up on the server](#set-it-up-on-the-server)
4. [Set up the phone](#set-up-the-phone)
5. [Using it](#using-it)
6. [When files leave the phone](#when-files-leave-the-phone)
7. [Settings](#settings)
8. [Commands](#commands)
9. [Troubleshooting](#troubleshooting)

## How it fits together

```
 Android phone (Termux, hourly on Wi-Fi)          Telegram bot
   camera  ─┐                                         │
   /Keep   ─┴── rclone ──►  Group A: the library  ◄───┘   (Mega + Koofr, pooled into one drive)
                                  │
                          nightly copy (files-sync)
                                  ▼
                            Group B: the mirror           (Google Drive + pCloud + Filen)

 Dragonfly ── /files/ ──► OpenList (files-browser) ── WebDAV ──► rclone (files-sync) ──► every account
```

The library is laid out like this, in a `Dragonfly` folder in each group A account. rclone puts
each new file in the account with the most free space, and every view shows them merged.

```
Camera/2026/12/PXL_20261229_101530123.jpg     the camera, by year and month
Keep/Images/2026-12/…  Keep/Documents/2026-12/…  Keep/Videos/…  Keep/Audio/…  Keep/Archives/…  Keep/Other/…
Keep/Links/2026-12/2026-12-29 101500 example.com.md      links you kept
Keep/Notes/2026-12/2026-12-29 101500 Remember the….md    notes and captions
Keep/WhatsApp/<chat>/<date>/index.html (+ media/, chat.txt, export.zip)
Keep/_Inbox/…        new arrivals, sorted every hour
.status/             phone.json and server.json, how the phone and server talk
```

Two containers join Dragonfly's Compose project (profile `files`):

- **files-sync** (built from `deploy/files/`) runs rclone. It mirrors the library at night,
  checks the accounts monthly and sorts `Keep/_Inbox` hourly. It also runs the Telegram inbox,
  reads the phone's status, and serves every account over WebDAV to the file manager.
- **files-browser** is OpenList at `/files`. It has no published port and sits on an internal
  network with Dragonfly and files-sync only. Dragonfly's gateway signs you in as its admin
  after your Google login and dashboard password. Changes (upload, rename, delete) are accepted
  only from the dashboard's own pages.

## Choosing accounts

Any account rclone supports works. For the ones you mentioned (free tiers change, so check each
provider's current terms):

| Provider | Free space | rclone | Notes |
|---|---|---|---|
| Mega | about 20 GB | yes (`mega`) | Your existing files stay where they are. Backups go in a `Dragonfly` folder, and the rest of the account shows in the file manager. Free accounts have a transfer quota. |
| Koofr | about 10 GB | yes (`koofr`) | Sign in with an app password from Koofr's settings, not your normal password. |
| pCloud | about 10 GB | yes (`pcloud`) | Signs in through the browser (see below). |
| Filen | about 10 GB | yes (`filen`) | Open source and end-to-end encrypted. |
| Google Drive | 15 GB, shared with Gmail and Photos | yes (`drive`) | Signs in through the browser (see below). |
| Icedrive | 10 GB | **no** | rclone has no Icedrive driver, and WebDAV is for paid plans only, so a free Icedrive can't be part of this. Use it by hand, or not at all. |
| Degoo | 100 GB | **no** | No API for rclone. To move your files off it, add Degoo as a storage in the file manager (OpenList has a Degoo driver), copy what you want into `Library/Keep/`, then close the account. |

**Splitting the groups:** give each group about the same free space, since the mirror has to hold
everything in the library. With the accounts above, a fair split is group A = Mega + Koofr
(about 30 GB) and group B = Google Drive + pCloud + Filen (about 35 GB). That gives you about
30 GB of backups, two copies of each. You can add accounts later.

## Set it up on the server

**1. Update Dragonfly** (or install it first: see the [README](../README.md#install-on-a-server-of-your-own-one-command)):

```bash
cd ~/apps/dragonfly && ./install.sh --update
```

When it asks *Set up Dragonfly Files now?*, answer **y**. Or answer n and run this later:

```bash
./install.sh --files
```

**2. Add your accounts.** The installer opens `rclone config`. For each account: `n` (new remote),
a short name (`mega`, `koofr`, `gdrive`, `pcloud`, `filen`), the provider's number from the list,
then the questions it asks. Leave the rest at their defaults. `q` quits when every account is in.

- **Mega, Filen:** email and password. If Mega uses two-factor sign-in, see
  [rclone's Mega page](https://rclone.org/mega/).
- **Koofr:** your email and an *app password* (Koofr web → Preferences → Password → app passwords).
- **Google Drive, pCloud:** sign in through a browser. The server has none, so answer **n** to
  *Use web browser to automatically authenticate?*. rclone then shows a command like
  `rclone authorize "drive" "…"`. Run it on a computer with a browser and
  [rclone installed](https://rclone.org/install/) (`brew install rclone` on a Mac), sign in, and
  paste the token it prints back into the server. For Drive, pick scope `1` (full access).

**3. Choose the groups.** The installer lists your accounts and asks for group A (the library),
group B (the mirror), and any accounts to show in the file manager only. It saves your answers
in `~/.config/dragonfly/files/files.json`.

**4. It starts.** files-sync checks every account, copies the library to the mirror (empty the
first time), sets up the file manager and builds its search index. Watch it work:

```bash
docker compose --project-directory ~/apps/dragonfly/deploy/server logs -f files-sync
```

Then open **Apps › Dev**. The **Files** panel at the top shows the phone, the mirror, the accounts,
space per group and the Keep inbox, with *Open file manager*. files-sync and files-browser also
appear as rows with their RAM, CPU and Start/Stop/Restart buttons.

The Telegram inbox uses the bot from Dragonfly's alerts. Without one, run `./install.sh --telegram`.

## Set up the phone

Android only (an iPhone can't run this in the background). It takes about ten minutes.

1. Install **Termux** and **Termux:API** from [F-Droid](https://f-droid.org) (the Play Store
   versions are outdated and don't work together). Open Termux:API once, then Termux.
2. On the server, make the phone's files:
   ```bash
   cd ~/apps/dragonfly && ./install.sh --files-phone
   ```
   This writes `~/dragonfly-phone/rclone.conf` (group A only: the phone never gets the mirror's
   sign-ins) and `dragonfly-backup.sh`, and prints the next commands.
3. In Termux, copy them over and set up. If the phone is on your tailnet, use the server's
   Tailscale name; otherwise use its address on your network:
   ```bash
   pkg install -y openssh
   scp YOU@SERVER:dragonfly-phone/{rclone.conf,dragonfly-backup.sh} ~/
   mkdir -p ~/.config/rclone && mv ~/rclone.conf ~/.config/rclone/ && chmod 600 ~/.config/rclone/rclone.conf
   bash ~/dragonfly-backup.sh setup
   ```
   `setup` installs rclone, jq and the Termux:API tools, and asks for storage access (allow it).
   It creates `/sdcard/Keep`, adds the share handlers and schedules the backup hourly on Wi‑Fi.
4. Run the first backup by hand with Termux open. Android stops background jobs after about ten
   minutes, and the first run uploads everything:
   ```bash
   dragonfly-backup run
   ```
   If it stops partway, run it again. Files already uploaded are skipped.
5. Delete `~/dragonfly-phone` on the server (`rm -r ~/dragonfly-phone`).

In Android's settings, set Termux's battery use to *Unrestricted*, or the hourly job may be
delayed.

## Using it

**Browse and search:** Apps › Dev › Files › *Open file manager* (or `<your Dragonfly address>/files/`).

- `Library` is your backup: the camera and Keep, merged across group A.
- Each account's folder shows the whole account, including your existing Mega files.
- Search (top right) finds files by name everywhere. The index is rebuilt after each nightly
  mirror, and each photo is found once, under `Library`.
- Click a photo for a gallery, a video to stream it, a PDF to read it. You can upload, rename and
  delete as in any file manager.
- To show another account, such as Degoo while you move off it, add it under the file manager's
  admin pages (Storages → Add). Mount it at its own path, such as `/Degoo`, and leave the storage
  at `/` alone: Dragonfly manages that one.

**Keep something:**

- **Telegram:** forward or send anything to your Dragonfly bot: photos, videos, files, voice
  notes, links, text. It replies with where the item went. Telegram lets bots download files up
  to 20 MB; use the phone for bigger ones. `/status` asks the bot how the backups are doing.
- **Phone share sheet:** share a file to **Termux** and choose *Edit*. It's copied to
  `/sdcard/Keep`. Share a link or text to Termux and it's saved as a note. The next backup uploads
  it, and the server files it within the hour.
- **The folder itself:** anything you save into `/sdcard/Keep` from any app.

**WhatsApp:** open the chat → ⋮ → More → *Export chat* → with or without media → share it to
Termux (*Edit*) or to the Telegram bot. The server turns it into
`Keep/WhatsApp/<chat>/<date>/index.html`: the conversation with photos, videos and voice notes in
place. Open it from the file manager. The original export is kept next to it. Only the chats you
export are saved, never all of WhatsApp.

## When files leave the phone

A file is removed from the phone only when all of these hold:

1. it was uploaded, and rclone found it in the library with the same size;
2. a nightly mirror run finished after that, so a second copy exists (the server records this in
   `.status/server.json`);
3. it is older than `KEEP_DAYS` (30);
4. it hasn't changed since it was uploaded.

The gallery forgets removed files, and they stay in the library and the mirror. Deleting
something from the library doesn't delete the mirror's copy straight away: the nightly copy moves
it to the mirror's `.trash/<date>/`, which is emptied after 30 days. If an unusually large number
of files would leave the mirror at once (500 by default), the mirror run stops and alerts you
instead.

## Settings

**Server:** `~/.config/dragonfly/files/files.json`. Restart files-sync after editing it:
`docker compose --project-directory ~/apps/dragonfly/deploy/server restart files-sync`.

| Key | Default | What it does |
|---|---|---|
| `library` | (asked) | Group A: rclone remotes the phone backs up to |
| `mirror` | (asked) | Group B: gets a copy of the library every night |
| `browse` | `[]` | Other remotes shown in the file manager only |
| `root` | `"Dragonfly"` | The folder in each group account that holds the library |
| `mirrorHour` | `3` | When the nightly copy starts (server's time zone, `FILES_TZ`) |
| `healthDays` | `30` | How often every account is checked |
| `trashDays` | `30` | How long the mirror keeps what you deleted |
| `maxDelete` | `500` | The mirror stops instead of deleting more files than this at once |
| `createPolicy` | `"mfs"` | Which group account gets a new file: most free space ([rclone union policies](https://rclone.org/union/#policy-descriptions)) |
| `organizeMinutes` | `60` | How often `Keep/_Inbox` is sorted |
| `maxConvertMB` | `500` | Bigger WhatsApp exports are left in the inbox rather than turned into a page |

`deploy/server/.env` (set by the installer): `FILES_ENABLED`, `FILES_CONFIG_DIR`, `FILES_TZ`,
`FILES_CACHE_SIZE` (rclone's cache for file manager uploads, default `2G`), and the generated
`FILES_ADMIN_PASSWORD` and `FILES_WEBDAV_PASSWORD`.

**Phone:** `~/.config/dragonfly-backup/config` in Termux: `CAMERA_DIRS` (default
`/sdcard/DCIM/Camera`), `KEEP_DIR` (`/sdcard/Keep`), `KEEP_DAYS` (30), `DELETE` (`0` never removes
anything), `CHARGING_ONLY` (`1` waits for the charger too; run `dragonfly-backup setup` after
changing it).

## Commands

On the server, from `~/apps/dragonfly`:

```bash
./install.sh --files          # set up, add or change accounts and groups
./install.sh --files-phone    # make the phone's rclone.conf and script
./install.sh --files-off      # turn it off (accounts, groups and your files are kept)
./install.sh --status         # includes Files: running, and the groups

F="docker compose --project-directory deploy/server exec files-sync python3 /app/dragonfly_files.py"
$F mirror      # copy the library to the mirror now
$F health      # check every account now (and send the Telegram summary)
$F organize    # sort Keep/_Inbox now
$F status      # what the Files panel shows, as JSON
docker compose --project-directory deploy/server logs -f files-sync     # what it's doing
```

On the phone, in Termux: `dragonfly-backup run` (back up now), `dragonfly-backup status`, and
`dragonfly-backup unschedule` (stop the hourly job).

## Troubleshooting

- **The Files panel says "Not set up".** Its message names the problem, such as a missing
  `files.json` or a remote that isn't in rclone.conf. Run `./install.sh --files`.
- **An account fails its check.** Its line under *Accounts* says why. A Google Drive or pCloud
  token that expired needs a new sign-in: `./install.sh --files`, answer y to *Add or change
  cloud accounts*, choose `e` (edit) for that remote, and keep its settings until it asks to
  sign in again.
- **The mirror failed with "quota" or "storage full".** Group B is full: add an account to it in
  `files.json`, or free space.
- **The phone hasn't backed up for days.** Check Termux's battery setting (*Unrestricted*), run
  `dragonfly-backup run` to see any error, and look at `~/.local/share/dragonfly-backup/log.txt`.
- **Nothing is removed from the phone.** Removal waits for a mirror run after the upload, and for
  files to be 30 days old. `dragonfly-backup status` shows how many are waiting.
- **The file manager shows its own login page.** Dragonfly couldn't sign in to it.
  `docker compose --project-directory deploy/server logs dragonfly | grep files` says why; usually
  files-browser is still starting.
- **Search misses a new file.** The index is rebuilt after the nightly mirror. Browsing always
  shows the current files, within a few minutes of an upload.
