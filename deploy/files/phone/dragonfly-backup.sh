#!/data/data/com.termux/files/usr/bin/bash
# Dragonfly Files on an Android phone, in Termux: back up the camera and the
# Keep folder to your library (group A) over Wi-Fi, then free the phone.
#
#   dragonfly-backup setup     install what it needs, the hourly Wi-Fi job and the share handlers
#   dragonfly-backup run       back up now (the job runs this)
#   dragonfly-backup status    what's been backed up and what's waiting to be removed
#   dragonfly-backup resume    carry on after a pause, once you've dealt with its reason
#   dragonfly-backup unschedule   stop the hourly job
#
# When a provider refuses something, it pauses and shows a notification: pressing
# on could get your accounts locked.
#
# A file is removed from the phone only when all of these hold:
#   1. it was uploaded and rclone found it in the library, same size;
#   2. a mirror run on the server finished after that (the server writes
#      .status/server.json to the library), so a second copy exists;
#   3. it is older than KEEP_DAYS (30 by default);
#   4. it hasn't changed since it was uploaded.
# Settings: ~/.config/dragonfly-backup/config. See docs/files.md in Dragonfly.
set -uo pipefail

VERSION=1
CONF_DIR="$HOME/.config/dragonfly-backup"
DATA_DIR="$HOME/.local/share/dragonfly-backup"
LEDGER="$DATA_DIR/ledger.tsv" # path, size, mtime, verified at, destination
LOG="$DATA_DIR/log.txt"
JOB_ID=4711
SELF="$HOME/.local/bin/dragonfly-backup"

# Defaults; the config file overrides them.
REMOTE="dflibrary:"
CAMERA_DIRS="/sdcard/DCIM/Camera"
KEEP_DIR="/sdcard/Keep"
KEEP_DAYS=30
DELETE=1
CHARGING_ONLY=0
KEEP_FREE_MB=200 # left free in the library
[[ -f $CONF_DIR/config ]] && . "$CONF_DIR/config"

# Gentle with the providers: no second try after an error, few requests at once,
# and three seconds between runs, since each one signs in.
export RCLONE_RETRIES=1 RCLONE_LOW_LEVEL_RETRIES=2 RCLONE_TPSLIMIT=3
PAUSED="$DATA_DIR/paused"
rclone() {
  local code=0
  sleep 3
  command rclone "$@" 2>"$DATA_DIR/last-error" || code=$?
  cat "$DATA_DIR/last-error" >&2
  # Anything but "not found" and a network without an answer is a refusal.
  if ((code != 0 && code != 3 && code != 4)) && [[ $1 != check ]] && grep -qE 'ERROR|CRITICAL|Failed' "$DATA_DIR/last-error" &&
    ! grep -qiE 'dial tcp|timeout|no such host|connection (refused|reset)|unreachable|no route|unexpected EOF|not found' "$DATA_DIR/last-error"; then
    grep -E 'ERROR|CRITICAL|Failed' "$DATA_DIR/last-error" | tail -n 1 | cut -c 1-300 >"$PAUSED"
  fi
  return "$code"
}
paused() { # says so once a run
  [[ -s $PAUSED ]] || return 1
  say "paused, nothing is contacted: $(<"$PAUSED")"
  say "next: check the accounts on the server (./install.sh --status), copy a new rclone.conf if one changed, then: dragonfly-backup resume"
  termux-notification --id dragonfly-backup --title "Dragonfly backup is paused" \
    --content "$(<"$PAUSED"). Open Termux and run: dragonfly-backup status" >/dev/null 2>&1 || true
}

say() { printf '%s %s\n' "$(date '+%F %T')" "$*" | tee -a "$LOG" >&2; }

write_default_config() {
  mkdir -p "$CONF_DIR"
  [[ -f $CONF_DIR/config ]] && return 0
  cat >"$CONF_DIR/config" <<'CONF'
# Dragonfly backup settings (bash). Run "dragonfly-backup setup" after changing CHARGING_ONLY.
REMOTE="dflibrary:"                 # the library remote in ~/.config/rclone/rclone.conf
CAMERA_DIRS="/sdcard/DCIM/Camera"   # space-separated; only the camera's own photos and videos
KEEP_DIR="/sdcard/Keep"             # anything you put or share here is kept
KEEP_DAYS=30                        # remove from the phone after this many days (once safe)
DELETE=1                            # 0: never remove anything from the phone
CHARGING_ONLY=0                     # 1: the hourly job waits for the charger too
CONF
}

setup() {
  echo "Installing rclone, jq, flock and Termux:API tools…"
  pkg install -y rclone jq util-linux termux-api >/dev/null || { echo "pkg install failed"; exit 1; }
  ls /sdcard/ >/dev/null 2>&1 || { termux-setup-storage; sleep 5; } # asks for storage access once
  mkdir -p "$DATA_DIR" "$HOME/.local/bin" "$HOME/bin" "$KEEP_DIR"
  write_default_config
  . "$CONF_DIR/config"
  if [[ $(realpath "$0") != "$(realpath "$SELF" 2>/dev/null)" ]]; then
    cp "$0" "$SELF"
  fi
  chmod 700 "$SELF"
  if ! grep -qx "${REMOTE%%:*}:" <<<"$(rclone listremotes 2>/dev/null)"; then
    echo "! rclone has no \"${REMOTE%%:*}\" remote yet. Copy the rclone.conf from ./install.sh --files-phone"
    echo "  to ~/.config/rclone/rclone.conf (chmod 600), then run: dragonfly-backup setup"
  fi
  # Share a file to Termux and choose "Edit": it is copied into the Keep folder.
  cat >"$HOME/bin/termux-file-editor" <<SH
#!/data/data/com.termux/files/usr/bin/bash
mkdir -p "$KEEP_DIR" && cp -n -- "\$1" "$KEEP_DIR/" && echo "Kept: \$(basename -- "\$1")" && sleep 1
SH
  # Share a link or text to Termux: it is saved as a note in the Keep folder.
  cat >"$HOME/bin/termux-url-opener" <<SH
#!/data/data/com.termux/files/usr/bin/bash
text="\$1"; stamp=\$(date '+%Y-%m-%d %H%M%S')
case "\$text" in http://*|https://*) kind=link ;; *) kind=note ;; esac
printf '# %s\n\n%s\n\n---\nSaved %s from the share sheet\n' "\${text:0:60}" "\$text" "\$stamp" >"$KEEP_DIR/\$stamp.\$kind.md"
echo "Kept the \$kind"; sleep 1
SH
  chmod 700 "$HOME/bin/termux-file-editor" "$HOME/bin/termux-url-opener"
  cat >"$HOME/.local/bin/dragonfly-backup-job" <<SH
#!/data/data/com.termux/files/usr/bin/bash
termux-wake-lock; "$SELF" run --scheduled; termux-wake-unlock
SH
  chmod 700 "$HOME/.local/bin/dragonfly-backup-job"
  local extra=()
  ((CHARGING_ONLY)) && extra=(--charging true)
  termux-job-scheduler --job-id "$JOB_ID" --script "$HOME/.local/bin/dragonfly-backup-job" \
    --network unmetered --period-ms 3600000 --persisted true "${extra[@]}" >/dev/null &&
    echo "✓ backs up every hour while on Wi-Fi$( ((CHARGING_ONLY)) && echo ' and charging')" ||
    echo "! couldn't schedule the job: is the Termux:API app installed (from F-Droid, like Termux)?"
  grep -q '.local/bin' "$HOME/.bashrc" 2>/dev/null || echo 'export PATH="$HOME/.local/bin:$PATH"' >>"$HOME/.bashrc"
  echo "✓ share files or links to Termux (choose Edit for files) to keep them"
  echo "  Run the first backup now, with Termux open: dragonfly-backup run"
}

unschedule() { termux-job-scheduler --cancel --job-id "$JOB_ID" && echo "✓ hourly job stopped"; }

# Where a camera file goes: Camera/YYYY/MM from the date in its name, else its time.
camera_dest() { # name mtime
  if [[ $1 =~ (20[0-9]{2})-?([01][0-9])-?([0-3][0-9])[_-]?[0-2][0-9][0-5][0-9] ]] ||
    [[ $1 =~ (20[0-9]{2})-([01][0-9])-([0-3][0-9]) ]]; then
    printf 'Camera/%s/%s' "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}"
  else
    date -d "@$2" '+Camera/%Y/%m'
  fi
}

declare -A SEEN=()
load_ledger() {
  [[ -f $LEDGER ]] || return 0
  local path size mtime _
  while IFS=$'\t' read -r path size mtime _; do SEEN["$path|$size|$mtime"]=1; done <"$LEDGER"
}

run() {
  mkdir -p "$DATA_DIR"
  exec 9>"$DATA_DIR/.lock"
  flock -n 9 || { say "another backup is running"; return 0; }
  paused && return 1
  type -P rclone >/dev/null || { say "rclone is missing: dragonfly-backup setup"; return 1; }
  local tmp
  tmp=$(mktemp -d) || return 1
  trap 'rm -rf "$tmp"' RETURN
  load_ledger
  local started
  started=$(date +%s)
  local -A batch_src=() batch_dest=()
  local n=0 uploaded=0 failed=0 deleted=0 waiting=0 nofit=0 room=-1 err="" key dest name size mtime rel src
  # 0. Nothing new and in touch today: don't sign in at all.
  if [[ ${1:-} == --scheduled && -z $(find $CAMERA_DIRS "$KEEP_DIR" -type f ! -name '.*' -newer "$DATA_DIR/in-touch" -print -quit 2>/dev/null) &&
    -n $(find "$DATA_DIR/in-touch" -mmin -720 2>/dev/null) ]]; then
    return 0
  fi
  # How much the library can take (-1: the accounts don't say).
  room=$(rclone about "$REMOTE" --json 2>>"$LOG" | jq -r '.free // -1' 2>/dev/null) || room=-1
  [[ $room =~ ^[0-9]+$ ]] || room=-1
  if ((room >= 0)); then room=$((room - KEEP_FREE_MB * 1048576)); ((room > 0)) || room=0; fi
  # 1. What's new: the camera's files and everything in Keep, not seen before.
  add() { # src_dir rel dest abs
    size=$(stat -c %s -- "$4") mtime=$(stat -c %Y -- "$4")
    [[ -n ${SEEN["$4|$size|$mtime"]:-} ]] && return 0
    if ((room >= 0)); then
      ((size <= room)) || { nofit=$((nofit + 1)); return 0; }
      room=$((room - size))
    fi
    key="$1|$3"
    if [[ -z ${batch_src[$key]:-} ]]; then
      n=$((n + 1)); batch_src[$key]=$1; batch_dest[$key]=$3
      echo "$key" >"$tmp/$n.key"
    fi
    local id
    id=$(grep -lxF -- "$key" "$tmp"/*.key | head -n 1); id=${id##*/}; id=${id%.key}
    printf '%s\n' "$2" >>"$tmp/$id.list"
    printf '%s\t%s\t%s\t%s\n' "$2" "$4" "$size" "$mtime" >>"$tmp/$id.meta"
  }
  for src in $CAMERA_DIRS; do
    [[ -d $src ]] || continue
    while IFS= read -r -d '' f; do
      name=${f##*/}
      [[ $name == .* ]] && continue # .pending-, .trashed- and other hidden files
      add "$src" "$name" "$(camera_dest "$name" "$(stat -c %Y -- "$f")")" "$f"
    done < <(find "$src" -maxdepth 1 -type f -print0)
  done
  if [[ -d $KEEP_DIR ]]; then
    while IFS= read -r -d '' f; do
      rel=${f#"$KEEP_DIR"/}
      [[ ${rel##*/} == .* ]] && continue
      add "$KEEP_DIR" "$rel" "Keep/_Inbox/$(date -d "@$(stat -c %Y -- "$f")" '+%Y-%m')" "$f"
    done < <(find "$KEEP_DIR" -type f -print0)
  fi
  # 2. Upload each batch, then keep a record of what rclone finds there.
  local id now
  for keyfile in "$tmp"/*.key; do
    [[ -e $keyfile ]] || break
    [[ ! -s $PAUSED ]] || { err="paused: $(<"$PAUSED")"; break; }
    id=${keyfile##*/}; id=${id%.key}; key=$(<"$keyfile")
    src=${batch_src[$key]} dest=${batch_dest[$key]}
    if ! rclone copy "$src" "$REMOTE$dest" --files-from "$tmp/$id.list" --no-traverse --transfers 2 2>>"$LOG"; then
      err="upload to $dest failed (see $LOG)"
    fi
    : >"$tmp/$id.match"
    rclone check "$src" "$REMOTE$dest" --files-from "$tmp/$id.list" --one-way --size-only \
      --match "$tmp/$id.match" 2>>"$LOG" || true
    now=$(date +%s)
    while IFS=$'\t' read -r rel f size mtime; do
      if grep -qxF -- "$rel" "$tmp/$id.match"; then
        printf '%s\t%s\t%s\t%s\t%s\n' "$f" "$size" "$mtime" "$now" "$dest/$rel" >>"$LEDGER"
        uploaded=$((uploaded + 1))
      else
        failed=$((failed + 1))
      fi
    done <"$tmp/$id.meta"
  done
  if ((failed)); then
    say "uploaded and verified $uploaded file(s); $failed not yet (tried again next run)"
  elif ((uploaded)); then
    say "uploaded and verified $uploaded file(s)"
  fi
  if ((nofit)); then
    err="the library has no room for $nofit file(s): add an account to group A or free some space"
    say "$err"
  fi
  if paused; then return 1; fi
  # 3. Free the phone: only what a finished mirror run has a second copy of.
  local mirror_at
  mirror_at=$(rclone cat "${REMOTE}.status/server.json" 2>/dev/null | jq -r '.mirrorAt // 0' 2>/dev/null) || mirror_at=0
  [[ $mirror_at =~ ^[0-9]+$ ]] || mirror_at=0
  now=$(date +%s)
  local path verified rest cur_size cur_mtime removed=()
  if [[ -f $LEDGER ]]; then
    : >"$tmp/ledger"
    while IFS=$'\t' read -r path size mtime verified rest; do
      [[ -f $path ]] || continue # gone from the phone: forget it
      cur_size=$(stat -c %s -- "$path") cur_mtime=$(stat -c %Y -- "$path")
      # Changed since: this record is stale (the new version gets its own).
      [[ $cur_size == "$size" && $cur_mtime == "$mtime" ]] || continue
      if ((DELETE && verified < mirror_at && now - mtime >= KEEP_DAYS * 86400)); then
        if rm -f -- "$path"; then
          removed+=("$path"); deleted=$((deleted + 1)); continue
        fi
      fi
      waiting=$((waiting + 1))
      printf '%s\t%s\t%s\t%s\t%s\n' "$path" "$size" "$mtime" "$verified" "$rest" >>"$tmp/ledger"
    done <"$LEDGER"
    mv "$tmp/ledger" "$LEDGER"
  fi
  if ((${#removed[@]})); then
    termux-media-scan "${removed[@]}" >/dev/null 2>&1 || true # the gallery forgets them
    say "removed $deleted file(s) from the phone (backed up and mirrored)"
  fi
  ((mirror_at == 0)) && ((DELETE)) && say "nothing is removed until the server's first mirror run finishes"
  # 4. Tell the server (Dragonfly shows it under Apps > Dev > Files).
  local free
  free=$(df -B1 --output=avail /sdcard 2>/dev/null | tail -n 1 | tr -d ' ') || free=0
  jq -n --arg at "$(date -u +%FT%TZ)" --arg device "$(getprop ro.product.model 2>/dev/null || echo Android)" \
    --argjson uploaded "$uploaded" --argjson failed "$failed" --argjson deleted "$deleted" \
    --argjson waiting "$waiting" --argjson keepDays "$KEEP_DAYS" --argjson free "${free:-0}" \
    --argjson deleteOn "$DELETE" --arg error "$err" --arg version "$VERSION" \
    '{updatedAt: $at, device: $device, uploaded: $uploaded, failed: $failed, deleted: $deleted,
      waitingToDelete: $waiting, keepDays: $keepDays, freeBytes: $free, deleteOn: ($deleteOn == 1),
      error: $error, version: $version}' |
    rclone rcat "${REMOTE}.status/phone.json" 2>>"$LOG" && ((failed == 0 && nofit == 0)) && touch -d "@$started" "$DATA_DIR/in-touch"
  # Keep the log short.
  [[ $(wc -l <"$LOG") -lt 2000 ]] || { tail -n 1000 "$LOG" >"$LOG.tmp" && mv "$LOG.tmp" "$LOG"; }
  [[ -z $err ]]
}

status() {
  load_ledger
  echo "Backed up and still on the phone: ${#SEEN[@]} file(s) (removed after $KEEP_DAYS days, once mirrored)"
  echo "Remote: $REMOTE   camera: $CAMERA_DIRS   keep: $KEEP_DIR   remove: $( ((DELETE)) && echo on || echo off)"
  [[ ! -s $PAUSED ]] || echo "PAUSED: $(<"$PAUSED") (dragonfly-backup resume carries on)"
  echo "Last log lines:"; tail -n 5 "$LOG" 2>/dev/null | sed 's/^/  /'
}

case ${1:-run} in
  setup) setup ;;
  run) run "${2:-}" ;;
  status) status ;;
  resume) rm -f "$PAUSED"; run ;;
  unschedule) unschedule ;;
  *) sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
