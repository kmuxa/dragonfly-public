# Dragonfly Files: phone backup and every cloud account in one place

An optional part of Dragonfly on a server of your own. Turn it on with `./install.sh --files`.

- **Phone backup over Wi‑Fi.** Your Android phone uploads the camera's photos and videos, plus
  anything you choose to keep, to free cloud accounts, and nothing from social media or downloads.
  It runs every hour while on Wi‑Fi and removes files from the phone only once they are safe.
- **Two copies.** Your accounts form two groups. Group A, *the library*, is what you use and
  arrange. Group B, *the mirror*, holds a second copy, kept up soon after changes and every night.
- **A Files page.** See what is syncing, from where to where and how far it is, what the next sync
  will do and when. Sync now, pause, resume or stop, there or from Telegram.
- **Keep what matters.** Send things to Dragonfly's Telegram bot, or share them to Termux on the
  phone. They are filed by type and month, and a WhatsApp chat export becomes a page you can read.
- **One file manager.** Files › *Open file manager* shows every account in one tree,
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
5. [Syncing](#syncing)
6. [Using it](#using-it)
7. [How it uses your accounts](#how-it-uses-your-accounts)
8. [When files leave the phone](#when-files-leave-the-phone)
9. [Settings](#settings)
10. [Commands](#commands)
11. [Troubleshooting](#troubleshooting)

## How it fits together

```
 Android phone (Termux, hourly on Wi-Fi)           Telegram bot
   camera       ─┐                                       │
   Keep         ─┤                                       │
   On my phone  ─┴ rclone ──►  Group A: the library  ◄───┘   (Mega + Koofr, pooled into one drive)
                                  │
                 sync (files-sync), soon after changes and nightly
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
On my phone/…        what also stays on the phone
.status/             phone.json and server.json, how the phone and server talk
```

Two containers join Dragonfly's Compose project (profile `files`):

- **files-sync** (built from `deploy/files/`) runs rclone. It keeps the library and the mirror in
  step, checks the accounts monthly and sorts `Keep/_Inbox` hourly. It also runs the Telegram inbox,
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
| Filen | about 10 GB, or none | yes (`filen`) | Open source and end-to-end encrypted. Needs an API key too. Since early 2026 a new account gets the free 10 GB only if the sign-up page says *Eligible*. **Check that before you finish:** it's never added later (see [Filen and its free 10 GB](#filen-and-its-free-10-gb)). |
| Google Drive | 15 GB, shared with Gmail and Photos | yes (`drive`) | Signs in through the browser (see below). |
| Icedrive | 10 GB | **no** | rclone has no Icedrive driver, and WebDAV is for paid plans only, so a free Icedrive can't be part of this. Use it by hand, or not at all. |
| Degoo | 100 GB | **no** | No API for rclone. To move your files off it, add Degoo as a storage in the file manager (OpenList has a Degoo driver), copy what you want into `Library/Keep/`, then close the account. |

**One free account per provider.** Most allow one per person. Several can get them all suspended
(see [How it uses your accounts](#how-it-uses-your-accounts)).

**A family can share one Dragonfly**, each person with their own accounts. The library is then one
shared space: a person's photos can land in anyone's account, and whoever can open the file manager
sees everything.

**Splitting the groups:** give each group about the same free space, since the mirror has to hold
everything in the library. With the accounts above, a fair split is group A = Mega + Koofr
(about 30 GB) and group B = Google Drive + pCloud + Filen (about 35 GB). That gives you about
30 GB of backups, two copies of each. You can add accounts later.

### Filen and its free 10 GB

Filen judges the connection you sign up with, once, and [doesn't add the space
afterwards](https://filen.io/hub/free-10-gb-at-signup-eligibility-check-before-creating-an-account/).
The account is still created, and shows 0 B. Connections that look like a VPN, proxy or hosting
network don't qualify. By its own account, some ordinary ones are flagged too: office, campus or public Wi-Fi, and
carrier-grade NAT, where an internet provider shares one address among many customers. So it can happen
without a VPN, and Filen doesn't tell you by email.

Before you finish signing up, look for *Eligible* on the page. If it says *Not eligible*, stop there.
Turn off any VPN, browser VPN, iCloud Private Relay or Tailscale *exit node* (Tailscale without an exit
node doesn't change how websites see you), or use another connection, and look again. If you already
have an account with 0 B and think it was misjudged, write to [Filen's support](https://filen.io/support)
with the approximate time you signed up and your connection details. Don't delete it first: we found
nothing from Filen on whether the same email can sign up again. To switch to another account, run
`./install.sh --files`, choose `e` for the old one and enter the new email, password and API key.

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
then its questions. **Press Enter for every question not listed here**, including *Edit advanced
config?* (No) and *Keep this remote?* (Yes). `q` quits when every account is in.

| Provider | What to answer |
|---|---|
| Mega | `user`: your email. `pass`: `y`, then your password. `2fa`: Enter, or **any 6 digits if you use two-factor sign-in** (see below). Sign in to Mega in a browser once first if the account is new. |
| Koofr | your email and an *app password* (Koofr web → Preferences → Password → App passwords), not your normal one |
| Filen | email, password, and an API key: run `export-api-key` in the [Filen CLI](https://github.com/FilenCloudDienste/filen-cli) |
| Google Drive | `client_id` and `client_secret`: [your own](https://rclone.org/drive/#making-your-own-client-id) (Google is retiring rclone's shared one during 2026). `scope`: **`1`, full access**. `service_account_file`: Enter. Then the browser sign-in. *Configure this as a Shared Drive (Team Drive)?* **`n`** |
| pCloud | `client_id` and `client_secret`: Enter. Then the browser sign-in |

**Why scope 1 for Google Drive?** The mirror has to write, and the file manager shows the files you
already have. Scope 3 (`drive.file`) can write too, but sees only files rclone made, so the file
manager wouldn't show the rest. Scopes 2 and 5 can't write, and 4 hides the files from you. A Shared
Drive is a team's drive in Google Workspace, which a personal account doesn't have.

**When you quit rclone, the installer signs in to every account straight away** and shows its free
space, or what's wrong with it:

- **Mega with two-factor sign-in** asks for a 6-digit code (two tries at most). A code lasts about 30 seconds and works
  once, so wait for a new one to appear and type it at once. rclone then keeps the session, so you
  aren't asked again. That is also why a code typed inside `rclone config` doesn't work: it has
  expired by the time it's used.
- **Google Drive and pCloud** without a finished sign-in start the browser sign-in below.

An account you skip, or that can't sign in, doesn't hold up the others. Run `./install.sh --files`
again when you're ready for it.

### Signing in through a browser

Google Drive and pCloud ask *Use web browser to automatically authenticate rclone with remote?*. A
server usually has no browser, so use the one on your computer, in either of these ways:

- **`y`, through an SSH tunnel** (easiest: nothing to install or paste).
  1. On the computer with your browser, open a second terminal (on Windows, PowerShell), run this
     and leave it open. The installer prints it with your own user and address filled in:
     ```bash
     ssh -L 53682:localhost:53682 YOU@SERVER
     ```
     `YOU@SERVER` is what you normally use to reach the server, such as its Tailscale name. Add
     `-p PORT` if its SSH port isn't 22. If the browser is on the server itself, skip this step.
  2. Answer `y` on the server. rclone prints a `http://127.0.0.1:53682/auth?state=…` link.
  3. Open that link in your computer's browser, sign in and allow access. rclone on the server says
     *Got code*. You can close the second terminal.
- **`n`, with rclone on your computer** ([install it](https://rclone.org/install/), the same version
  if you can). The server prints a command such as `rclone authorize "pcloud"`. Run it on your
  computer and sign in. It prints a long token between `--->` and `<---End paste`: copy all of it,
  and paste it at `config_token>` on the server. **Signing in isn't enough: without this paste,
  no token is saved** and the account says *empty token found*.

pCloud keeps each account in the US or the EU. With the tunnel, rclone notices which by itself; with
a pasted token, the installer tries both.

If you get stuck:

| What you see | What to do |
|---|---|
| `client_id>` or `client_secret>` for pCloud | Press Enter. Blank is right, and isn't why a token is empty |
| `config_token>`, and you don't have rclone on your computer | You answered `n`. Press Ctrl+C, run `./install.sh --files` again, answer `n` to *Add or change cloud accounts*, and `y` when rclone asks about the browser |
| The link doesn't open | The tunnel is closed or runs on another computer than the browser. Start it again there and reload the link |
| The tunnel says *connect failed: Connection refused* | rclone isn't waiting yet. Answer `y` on the server first, then open the link it prints |
| The tunnel says *Address already in use* | An earlier tunnel or an rclone on your computer is still open. Close it and try again |
| The tunnel says *administratively prohibited* | The server's SSH doesn't allow tunnels (`AllowTcpForwarding no`). Use `n` instead |
| An account is listed as *not signed in yet* | You needn't edit it. Run `./install.sh --files` and answer `n` to *Add or change cloud accounts*: it asks for what's missing |

**3. Choose the groups.** The installer lists your accounts and asks for group A (the library),
group B (the mirror), and any accounts to show in the file manager only. It saves your answers
in `~/.config/dragonfly/files/files.json`.

**To add an account later,** run `./install.sh --files`, answer `y` to *Add or change cloud accounts*,
add it with `n`, and quit with `q`. Answer `y` to *Keep these groups?* and the installer asks only where
the new one goes. To change an account, use `e` instead; to delete one, `d`, and it's taken out of the
groups for you. Your other accounts and settings stay as they are.

**4. It starts.** files-sync checks every account and its free space, copies the library to the
mirror (empty the first time), sets up the file manager and builds its search index. Watch it work:

```bash
docker compose --project-directory ~/apps/dragonfly/deploy/server logs -f files-sync
```

Then open the **Files** page in the menu. files-sync and files-browser also appear under Apps › Dev
as rows with their RAM, CPU and Start/Stop/Restart buttons.

The Telegram inbox uses the bot from Dragonfly's alerts. Without one, run `./install.sh --telegram`.

## Set up the phone

Android only (an iPhone can't run this in the background). It takes about ten minutes.

1. Install both of these from F-Droid. On each page, *Download APK* is enough; you don't need the F-Droid app:
   - **Termux**: <https://f-droid.org/packages/com.termux/>
   - **Termux:API**: <https://f-droid.org/packages/com.termux.api/>

   Google Play has no Termux:API, and its Termux can't work with this one, since both must come from the
   same place. If you have Termux from Google Play, uninstall it first. Open Termux:API once, then Termux.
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
   It creates `/sdcard/Keep` and `/sdcard/DCIM/On my phone`, adds the share handlers and schedules the backup hourly on Wi‑Fi.
4. Run the first backup by hand with Termux open. Android stops background jobs after about ten
   minutes, and the first run uploads everything:
   ```bash
   dragonfly-backup run
   ```
   If it stops partway, run it again. Files already uploaded are skipped.
5. Delete `~/dragonfly-phone` on the server (`rm -r ~/dragonfly-phone`).

In Android's settings, set Termux's battery use to *Unrestricted*, or the hourly job may be
delayed.

For home-screen buttons (*Back up now*, *Pause backup*, *Resume backup*), install
[**Termux:Widget**](https://f-droid.org/packages/com.termux.widget/) and add its widget to the home screen.

After an update of Dragonfly that changes the phone's script, run `./install.sh --files-phone` again,
copy `dragonfly-backup.sh` to the phone and run `bash ~/dragonfly-backup.sh setup`. Older scripts
keep working, but don't wait while Files is paused.

## Syncing

**The rule: the Library is the truth, and new files are welcome from either side.**

| You do this | What happens at the next sync |
|---|---|
| Add, change, move or rename in `Library/` | The mirror follows. A moved file is moved there too, not copied again |
| Delete in `Library/` | The mirror's copy goes to its trash for 30 days |
| Add a file to a mirror account's `Dragonfly` folder | It's brought into the library, so it ends up in both |
| Delete, move or edit something in a mirror | The mirror is repaired from the library. An edited copy goes to the trash first |
| Put files elsewhere in an account | They are never touched or mirrored |

**When it runs:** every night at 03:00, when you press *Sync now*, and 30 minutes after the last
change it notices (in the file manager, from Telegram, the inbox or the phone), at most every
3 hours. Each further change starts the 30 minutes again. A change you make on a provider's own website
or app isn't noticed by itself: it's found by the next sync. The Files page shows when that is, and why.

**The buttons,** on the Files page and under the Telegram bot's messages about files:

- **Sync now** compares both sides, then does only what is needed.
- **Pause** lets the files in progress finish, then holds everything automatic: syncing, sorting the
  inbox, and the phone's uploads and removals. Choose for how long, or until you resume. The file
  manager keeps working, so this is the time to rearrange things in peace. After three days you get a
  reminder.
- **Resume** carries on where it was. An account that was paused because its provider refused something
  stays paused: that has its own button, *Carry on*, for when you've dealt with the reason.
- **Stop** ends this sync at once. Finished files stay, the unfinished one starts over next time, and
  the schedule goes on.
- **Check for changes** says what a sync would do, and changes nothing.

*Stop* on files-sync's row under Apps › Dev is different: it turns off the whole service, and the
file manager can't reach your accounts either.

**It asks first** (on the page and by Telegram) when more than 500 files would leave the mirror, when a
library account suddenly shows none of its files, or when it finds files in the mirror from before it kept
a record. Everything else goes on meanwhile. Moved files never count as removed.

**Google documents** (Docs, Sheets, Slides) come into the library as an export, such as `.docx`. The original
stays in Google Drive as the mirror's copy: moving it in the library moves the original, and editing it in
Google brings a fresh export in. Edit the export in the library, and that replaces the original, which goes to the
trash. Move them into Google Drive's own `Dragonfly` folder, not straight into `Library` in the file manager:
that would leave you with the export only.

**Trash:** the *Trash* tab lists what you deleted, with the days left. *Restore* puts files back in the
library, in the folder they had in the mirror.

**Starting with files you already have:** in the file manager, open the account they're in and move them into its
`Dragonfly` folder. That is quick, since nothing leaves the account. In a library account they're in `Library` at
once; from a mirror account the next sync brings them in. Then arrange them under `Library`. Moving them
straight from a mirror account to `Library` works too, but each file travels through the server while you wait.

**Activity** lists what was done, by whom and from where to where: syncs, what you change in the file
manager, the phone, Telegram and the inbox. What you do on a provider's own website isn't in it.

## Using it

**Browse and search:** Files › *Open file manager* (or `<your Dragonfly address>/files/`).

- `Library` is your backup: the camera and Keep, merged across group A.
- Each account's folder shows the whole account, including your existing Mega files.
- Search, on the Files page or in the file manager (top right), finds files and folders by name in every
  account, not by what is in them. Several words must all be in the name. Each photo is found once, under
  `Library`. In the file manager, it looks in the folder you're in and those below. It keeps
  itself up to date: folders are looked at again a minute or so after you, the phone, Telegram or a sync change them
  (or when you open them), and all of it is rebuilt weekly. *Rebuild now*, under Schedule, does it at once.
- Click a photo for a gallery, a video to stream it, a PDF to read it. You can upload, rename and
  delete as in any file manager.
- To show another account, such as Degoo while you move off it, add it under the file manager's
  admin pages (Storages → Add). Mount it at its own path, such as `/Degoo`, and leave the storage
  at `/` alone: Dragonfly manages that one.

**Keep something:**

- **Telegram:** forward or send anything to your Dragonfly bot: photos, videos, files, voice
  notes, links, text. It replies with where the item went. Telegram lets bots download files up
  to 20 MB; use the phone for bigger ones.
- **Ask the bot:** it speaks for the whole server, so what is about files starts with `/files`. Type `/` to see them all:
  `/files` shows how it's going, with buttons. `/files_sync` syncs now, `/files_pause` (`30m`, `1h`, `tonight`,
  `tomorrow`, or nothing for until you resume), `/files_resume` and `/files_stop` control it, and `/files_check` says
  what a sync would do.
- **Phone share sheet:** share a file to **Termux** and choose *Edit*. It's copied to
  `/sdcard/Keep`. Share a link or text to Termux and it's saved as a note. The next backup uploads
  it, and the server files it within the hour.
- **The folder itself:** anything you save into `/sdcard/Keep` from any app.

**WhatsApp:** open the chat → ⋮ → More → *Export chat* → with or without media → share it to
Termux (*Edit*) or to the Telegram bot. The server turns it into
`Keep/WhatsApp/<chat>/<date>/index.html`: the conversation with photos, videos and voice notes in
place. Open it from the file manager. The original export is kept next to it. Only the chats you
export are saved, never all of WhatsApp.

## How it uses your accounts

**It never does anything that could get an account locked or suspended.** Providers lock accounts that
keep signing in or asking after being told no, so:

- **A refusal stops it at once.** If a provider refuses a sign-in, says there are too many requests, or
  answers something unexpected, that account (or task) is paused and never tried again on its own.
  Dragonfly's Telegram bot tells you once what happened and what to do. The others carry on.
- **You decide when it goes on:** run `./install.sh --files` to sign in again, or send `/files_resume` (or
  `/files_resume mega`) to the bot after dealing with the reason. After "too many sign-ins", an account is
  left alone for a day even if you ask.
- **No answer at all** (network trouble, not a refusal) gets three more tries, 30 minutes, 2 hours and
  6 hours apart, then it's paused too.
- **Few sign-ins, few requests.** One signed-in connection serves the file manager, syncing, Keep and the
  phone's status, so a sync signs in to nothing. The Files page never contacts a provider to show itself.
  Free space is read once a day, and before a sync. Requests are limited to three a second,
  sign-ins are three seconds apart, and if there are ever more than expected, everything stops and
  you're told. The phone pauses in the same way, with a notification.
- **One account per provider, unless you say otherwise.** Of several Mega, Koofr, pCloud or Filen
  accounts, only the first in `files.json` is used. [Koofr's terms](https://koofr.eu/tos/) forbid
  several free accounts to get around the limits, and [pCloud's](https://www.pcloud.com/terms_and_conditions.html)
  treat a second one in your name as abuse; both can suspend you. If they belong to different people
  or are paid for, say so when `./install.sh --files` asks (`severalAllowed` in `files.json`).
  pCloud's terms also forbid automated use heavier than a person's in a browser. Read your providers'
  terms: following them is up to you.

Free space comes first, too:

- **A full account gets no new files** (less than `keepFreeMB`, 200 MB, free). They go to the
  others in its group, and the files it holds stay in use.
- **If the mirror can't take everything**, it copies what fits and tells you how much is missing.
  The phone doesn't upload what the library has no room for, either.
- **While an account is away**, its files can't be seen, so none of them are removed or copied twice, and
  nothing is removed from the phone. The others carry on. If it's gone for good, take it out of `files.json`.
- **Each account is looked at by itself.** One that fails in the middle of a sync is left out of it; its
  files never count as deleted.

## When files leave the phone

The hourly job looks in three places only. Screenshots, downloads and WhatsApp stay out of it.

| On the phone | In the library | Removed from the phone? |
|---|---|---|
| The camera's own folder, `DCIM/Camera` (not the folders inside it) | `Camera/<year>/<month>` | yes, as below |
| `Keep`: anything you want filed in the library | `Keep/…`, sorted by type | yes, as below |
| `DCIM/On my phone`: what you want to carry with you | `On my phone/…` | **never** |

**To keep something on the phone,** move it to the *On my phone* album, before or after it's backed up. A photo
that was already backed up isn't uploaded again and stays where it is in the library. Move it back to the camera's
folder, and the usual rules apply again. `setup` makes the folder, but gallery apps list it only once something is in
it: move the first photo there with your phone's Files app. To never remove anything at all, set `DELETE=0`
(see [Settings](#settings)).

A file is removed from the phone only when all of these hold:

1. it was uploaded, and rclone found it in the library with the same size;
2. a later sync finished with everything copied, so a second copy exists (the server records in
   `.status/server.json` up to when that is so, and what arrives during a sync isn't counted);
3. it is older than `KEEP_DAYS` (30);
4. it hasn't changed since it was uploaded;
5. it is in the camera's folder or in `Keep` at that moment.

The gallery forgets removed files, and they stay in the library and the mirror. Deleting
something from the library doesn't delete the mirror's copy straight away: the next sync moves
it to the mirror's `.trash/<date>/`, which is emptied after 30 days (see [Syncing](#syncing)).

## Settings

**Server:** `~/.config/dragonfly/files/files.json`. Restart files-sync after editing it:
`docker compose --project-directory ~/apps/dragonfly/deploy/server restart files-sync`.

| Key | Default | What it does |
|---|---|---|
| `library` | (asked) | Group A: rclone remotes the phone backs up to |
| `mirror` | (asked) | Group B: holds the second copy |
| `browse` | `[]` | Other remotes shown in the file manager only |
| `root` | `"Dragonfly"` | The folder in each group account that holds the library |
| `mirrorHour` | `3` | When the nightly sync starts (server's time zone, `FILES_TZ`) |
| `syncAfterMinutes` | `30` | Sync this long after the last change it notices; `0`: only at night and when you ask |
| `syncEveryHours` | `3` | The least time between two of those |
| `healthDays` | `30` | How often every account is checked |
| `trashDays` | `30` | How long the mirror keeps what you deleted |
| `maxDelete` | `500` | Ask you before more files than this leave the mirror at once |
| `createPolicy` | `"mfs"` | Which group account gets a new file: most free space ([rclone union policies](https://rclone.org/union/#policy-descriptions)) |
| `organizeMinutes` | `60` | How often `Keep/_Inbox` is sorted |
| `maxConvertMB` | `500` | Bigger WhatsApp exports are left in the inbox rather than turned into a page |
| `keepFreeMB` | `200` | Space left free in every account; one with less counts as full |
| `severalAllowed` | `[]` | Providers whose terms let you use several accounts here, such as `["koofr"]` |

`deploy/server/.env` (set by the installer): `FILES_ENABLED`, `FILES_CONFIG_DIR`, `FILES_TZ`,
`FILES_CACHE_SIZE` (rclone's cache for file manager uploads, default `2G`), and the generated
`FILES_ADMIN_PASSWORD`, `FILES_WEBDAV_PASSWORD` and `FILES_CONTROL_TOKEN`.

**Phone:** `~/.config/dragonfly-backup/config` in Termux: `CAMERA_DIRS` (default
`/sdcard/DCIM/Camera`), `KEEP_DIR` (`/sdcard/Keep`), `STAY_DIR` (`/sdcard/DCIM/On my phone`; `""` for none), `KEEP_DAYS` (30), `DELETE` (`0` never removes
anything), `CHARGING_ONLY` (`1` waits for the charger too; run `dragonfly-backup setup` after
changing it), `KEEP_FREE_MB` (space left free in the library, 200).

## Commands

On the server, from `~/apps/dragonfly`:

```bash
./install.sh --files          # set up, add or change accounts and groups, sign in again
./install.sh --files-phone    # make the phone's rclone.conf and script
./install.sh --files-off      # turn it off (accounts, groups and your files are kept)
./install.sh --status         # includes Files: running, and the groups

F="docker compose --project-directory deploy/server exec files-sync python3 /app/dragonfly_files.py"
$F mirror      # sync the library and the mirror now, and wait for it
$F check       # what a sync would do, on the Files page; changes nothing
$F pause 1h    # hold everything automatic (30m, 1h, tonight, tomorrow, or until you resume)
$F stop        # stop the sync that is running
$F accounts    # show every account and its free space
$F resume      # end your pause; or carry on after a refusal, once you've dealt with its reason
$F health      # the monthly check now (and send the Telegram summary)
$F organize    # sort Keep/_Inbox now
$F status      # what is known about the accounts, the phone and the last sync, as JSON
docker compose --project-directory deploy/server logs -f files-sync     # what it's doing
```

On the phone, in Termux: `dragonfly-backup run` (back up now), `dragonfly-backup status`,
`dragonfly-backup pause` (this phone only), `dragonfly-backup resume` and `dragonfly-backup unschedule` (stop the hourly job).

## Troubleshooting

- **The Files page says controls aren't set up.** Run `./install.sh` once: it makes the token they need.
- **Files under Apps › Dev says "Not set up".** Its message names the problem, such as a missing
  `files.json` or a remote that isn't in rclone.conf. Run `./install.sh --files`.
- **An account isn't connected.** Its line under *Accounts* and `./install.sh --status` say why. Run
  `./install.sh --files` and answer n to *Add or change cloud accounts*: it signs in to each one
  again and asks only for what's missing.
  - *Needs a fresh 2FA code*, *Mega refused the 2FA code*: have your authenticator app open.
  - *Mega is refusing sign-ins*: there were too many. It's left alone for a day. Check meanwhile that you
    can sign in on mega.nz, then run `./install.sh --files`.
  - *Paused*: the message gives the provider's own words. Sign in on its website, look for an email from
    it, then send `/files_resume` to the bot.
  - *A second … account*: see [How it uses your accounts](#how-it-uses-your-accounts).
  - *The browser sign-in wasn't finished*, *empty token found*: the token never reached the server.
    See [Signing in through a browser](#signing-in-through-a-browser).
  - *Google Drive's sign-in expires every 7 days*: your Google app is still in *Testing*. In the
    Google Cloud console, open *Audience* and choose *Publish app*, then sign in once more.
  - *The provider gives this account no storage* (Filen shows 0 B): see
    [Filen and its free 10 GB](#filen-and-its-free-10-gb). It does no harm where it is, since nothing is
    saved there. To stop using it, delete it in rclone (`./install.sh --files`, then `d`).
- **A provider's own website fails or stalls when you sign in.** Wait a few minutes between tries: a
  burst of sign-ins can look like an attack. If other sites stall at the same moments, it's your
  internet connection.
- **The file manager says "failed to list objs … connection refused".** No account is connected yet,
  or files-sync isn't running. `./install.sh --status` says which.
- **A file is left out after an error.** *Sync now* tries it again; the activity list says what the provider
  answered. Some providers refuse certain names or sizes: rename it, or put it in another account.
- **The mirror is out of room.** Group B can't hold everything in the library: add an account to it
  (`./install.sh --files`), or free space.
- **The phone hasn't backed up for days.** Check Termux's battery setting (*Unrestricted*), run
  `dragonfly-backup run` to see any error, and look at `~/.local/share/dragonfly-backup/log.txt`.
- **Nothing is removed from the phone.** Removal waits for a sync after the upload that copied everything,
  and for files to be 30 days old. `dragonfly-backup status` shows how many are waiting.
- **The file manager shows its own login page.** Dragonfly couldn't sign in to it.
  `docker compose --project-directory deploy/server logs dragonfly | grep files` says why; usually
  files-browser is still starting.
- **Search misses a file.** Schedule on the Files page says from when the index is. A file you added
  on a provider's website is found after you open its folder in the file manager, or after *Rebuild now*. Browsing
  always shows the current files, within a few minutes.
