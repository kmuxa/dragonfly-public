# Media stack (when you have a VM)

Jellyfin (video), Navidrome (music), qBittorrent + TorrServer (torrents → streams), Jellyseerr (search and
one-click add). All in [`docker-compose.yml`](docker-compose.yml). **Not deployed yet** and **untested**:
none of the free PaaS hosts can run it (see the hosting table in the main README).

## Why a VM
Torrents need an always-on process and a disk. Render free has neither; Modal, Koyeb and Azure Container
Apps scale to zero. The free option is an **Oracle Cloud Always Free** ARM VM (2 OCPU, 12 GB RAM, 200 GB).
A €4/month Hetzner CX22 is the paid shortcut if Oracle has no capacity.

## Setup (Oracle, ~30 minutes)
1. cloud.oracle.com → sign up (card for verification; Always Free never bills) → region close to you (Frankfurt/London).
2. Compute → Instances → Create: shape **VM.Standard.A1.Flex**, 2 OCPU / 12 GB, Ubuntu 24.04, 100+ GB boot volume.
   "Out of capacity" is common; retry at different hours or use a smaller shape first.
3. SSH in, install Docker: `curl -fsSL https://get.docker.com | sh && sudo usermod -aG docker $USER`.
4. `git clone <this repo> && cd dragonfly/media && docker compose up -d`.
5. Open ports 8096/4533/5055 **only** to yourself. Easiest: install [Tailscale](https://tailscale.com) on the
   VM and your phone, and use the `100.x` address. Alternative: a Cloudflare Tunnel with Access in front.
6. Jellyfin → `http://<vm>:8096` → wizard → add library `/media`. Navidrome → `/music`.
7. qBittorrent → Settings → Downloads → tick **Download in sequential order** and **first/last piece first**.
8. In Dragonfly's `.env`: `SVC_JELLYFIN_URL`, `SVC_NAVIDROME_URL`, `SVC_QBITTORRENT_URL`, `SVC_TORRSERVER_URL`,
   `SVC_JELLYSEERR_URL` → the tiles light up and Gatus can watch them.
9. Optional: run Dragonfly on the same VM (`docker run … -v /var/run/docker.sock:/var/run/docker.sock:ro`) and
   add a `docker-containers` widget to the Engine room: the `glance.*` labels are already on every container.

## Streaming without downloading
- **Stremio** (phone/TV app) + **AIOStreams** is the quickest "press play": it merges torrent, debrid and
  Google Drive sources. No server needed. Links are on the Services page.
- **TorrServer**: paste a magnet, get an HTTP stream URL; Jellyfin plays it via a `.strm` file.
- **qBittorrent sequential**: start watching after ~1 minute while it finishes.
- A **debrid** service (Real-Debrid, ~€3/month) would make this reliable and fast; you chose torrent-only for now.
  If that changes: add Zurg + rclone (mounts Real-Debrid as a drive for Jellyfin) — one extra compose service.

Most torrent indexers carry copyrighted material. What you point these tools at is your call; the stack
itself is content-neutral (Internet Archive, Blender films and Linux ISOs all work the same way).

See [`../docs/mirror-tracker.md`](../docs/mirror-tracker.md) for the multi-source mirror design.
