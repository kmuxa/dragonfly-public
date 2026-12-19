# Standalone Gatus recipe

On a server of your own, run the whole dashboard instead: see [`../server/README.md`](../server/README.md).
It discovers every container and service there and sends Telegram alerts.

This recipe is ready for a selected Linux host; no cloud resources are provisioned and
Dragonfly continues using its embedded Gatus. It uses the pinned upstream v5.37.0 UI at `/`,
the same `bridge -gatus-config` generator and inventory as Dragonfly, and persistent SQLite.
Only your own Live/Staging deployments are checked. The compose file mounts `config/monitoring.json`; point that mount at your `config/monitoring.local.json` if you keep one. Gatus publishes its own port at `127.0.0.1:8882`; no provider bridge is needed.

From this directory, with Docker Compose v2.30+ (raw secret env-file support):

```sh
docker compose -f compose.yml config -q
docker compose -f compose.yml up -d --build
docker compose -f compose.yml logs --tail=30 gatus
```

On macOS, start Colima only if needed (`colima start --runtime docker --cpu 2 --memory 2`),
then select and verify `docker context use colima` / `docker context show`. Never start Docker Desktop.
On Linux, use the native Docker engine. The generator is limited to 0.25 CPU/64 MiB; Gatus to
0.5 CPU/256 MiB. No other dashboard stack is started. Public defaults are loaded before the
optional root `.env`; environment-specific health tokens and URLs remain there, never in Git.
Use a minimal monitoring-only `.env` on the selected host. Unset or blank Staging NATS settings
generate no check and cannot inherit Live settings.

After changing the inventory, URLs or tokens, regenerate and restart:

```sh
docker compose -f compose.yml up --build --force-recreate check-generator
docker compose -f compose.yml up -d --force-recreate gatus
```

The generated volume contains private URLs in a mode-0600 file; bearer tokens stay environment
references. Preserve the volume's permissions and restrict host access. The configuration mount
disables Docker's initial volume copy so the upstream image's example checks cannot be added during
first startup. Never publish this UI or its API directly to the internet. The host port is bound to
`127.0.0.1:8882`; from your computer:

```sh
ssh -N -L 127.0.0.1:8882:127.0.0.1:8882 user@selected-host
```

Open http://localhost:8882. SSH supplies access control here; this standalone UI has no Google
login. Dragonfly's `/gatus/` continues to require its existing Google login. Wiring Dragonfly to
a remote instance and choosing that connection's authentication remain deferred with host selection.

## Backups and recovery

Take a consistent backup with Gatus stopped. Run on the Docker host from this directory:

```sh
mkdir -p backups
docker compose -f compose.yml stop gatus
docker run --rm --cpus 0.25 --memory 32m \
  -v dragonfly-monitoring-data:/data:ro -v "$PWD/backups:/backup" \
  alpine:3.24 tar -czf /backup/gatus-data.tgz -C /data .
docker compose -f compose.yml start gatus
```

Copy the archive off the host, retain dated versions, and protect it along with the inventory and
the monitoring secrets. Restore only into an empty volume with Gatus stopped: mount the target
volume at `/data` and extract the archive there, then start Gatus and inspect its logs/history.
Test restoration before depending on the backup. `docker compose down` preserves history;
`docker compose down -v` deletes it. The embedded dashboard still uses `/tmp/gatus.db` and loses
history when its container is replaced.

Render and Modal settings are unchanged. [Render Free](https://render.com/docs/free) can sleep,
and the current [Modal configuration](https://modal.com/docs/guide/cold-start) can scale down;
neither supplies continuous monitoring as configured. An
[Oracle Always Free VM](https://docs.oracle.com/en-us/iaas/Content/FreeTier/freetier_topic-Always_Free_Resources.htm)
is one possible host, subject to capacity and reclamation limits, with no assumption of free,
uninterrupted availability. Host selection and provisioning remain deferred.
