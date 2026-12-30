#!/bin/sh
# Tests dragonfly-backup.sh with stand-ins for Android's tools and a local folder as the
# library. Only in a throwaway container, since it replaces commands such as sleep:
#   docker run --rm -v "$PWD/deploy/files":/src:ro --entrypoint sh dragonfly-files:test /src/phone/test_backup.sh
# shellcheck disable=SC2034 # ok() evaluates its test, so what that uses looks unused
[ -f /.dockerenv ] || { echo "run this in a container (see the top of this file)"; exit 2; }
[ -n "${BASH_VERSION:-}" ] || { apk add -q bash jq coreutils findutils util-linux && exec bash "$0"; exit 2; }
set -u
unset RCLONE_CONFIG RCLONE_CACHE_DIR XDG_CACHE_HOME
script=$(dirname "$(realpath "$0")")/dragonfly-backup.sh
export HOME=/tmp/h
data=$HOME/.local/share/dragonfly-backup conf=$HOME/.config/dragonfly-backup
cam=/tmp/cam keep=/tmp/keep stay="/tmp/On my phone" lib=/tmp/lib
mkdir -p $HOME/bin $lib/.status $cam $keep "$conf" $HOME/.config/rclone /sdcard /data/data/com.termux/files/usr/bin
ln -s /bin/bash /data/data/com.termux/files/usr/bin/bash
for t in termux-notification termux-media-scan termux-job-scheduler termux-setup-storage pkg getprop sleep; do
  printf '#!/bin/sh\n[ %s = getprop ] && echo Pixel\nexit 0\n' $t >/usr/local/bin/$t
  chmod +x /usr/local/bin/$t
done
printf '[dflibrary]\ntype = alias\nremote = %s\n' $lib >$HOME/.config/rclone/rclone.conf
settings() { printf 'REMOTE=dflibrary:\nCAMERA_DIRS=%s\nKEEP_DIR=%s\nSTAY_DIR="%s"\nKEEP_FREE_MB=1\n' $cam $keep "$1" >"$conf/config"; }
settings "$stay"
# Counts every contact with the library, and what is uploaded.
mv /usr/local/bin/rclone /usr/local/bin/rclone.real
printf '#!/bin/sh\necho "$1" >>/tmp/contacts\nexec rclone.real "$@"\n' >/usr/local/bin/rclone
chmod +x /usr/local/bin/rclone
: >/tmp/contacts

bad=0
ok() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; bad=1; sed 's/^/       /' /tmp/o; fi; }
run() { bash "$script" "$@" >/tmp/o 2>&1; }
contacts() { wc -l </tmp/contacts; }
copies() { grep -c '^copy$' /tmp/contacts; }
server() { echo "$1" >$lib/.status/server.json; }
mirrored() { server "{\"mirrorAt\":$(($(date +%s) + 60))}"; } # everything so far has a second copy
photo() { mkdir -p "$(dirname "$1")"; echo "$2" >"$1"; touch -d "$3" "$1"; }
phone() { jq -r "$1" $lib/.status/phone.json; }

photo $cam/PXL_20261101_101010.jpg a '40 days ago'
run setup
ok "setup makes the home-screen buttons and the folders" '[ -x "$HOME/.shortcuts/Back up now" ] && grep -q "\" pause" "$HOME/.shortcuts/Pause backup" && [ -d "$stay" ]'

# Pausing
server '{"mirrorAt":0,"hold":true,"holdUntil":0}'
run run
ok "paused on the dashboard: nothing is uploaded" '[ ! -d $lib/Camera ] && grep -q "paused on the dashboard" /tmp/o'
c=$(contacts); run run --scheduled
ok "and it isn't asked again at once" '[ $(contacts) = $c ]'
server '{"mirrorAt":0,"hold":true,"holdUntil":1000}'; run run
ok "a pause that ended: uploaded, and still on the phone" '[ -f $lib/Camera/2026/11/PXL_20261101_101010.jpg ] && [ -f $cam/PXL_20261101_101010.jpg ]'
run pause; c=$(contacts); photo $cam/new.jpg b now; run run
ok "paused on the phone: no contact" '[ $(contacts) = $c ] && grep -q "you paused" /tmp/o'
echo refused >"$data/paused"; run resume
ok "resuming your pause keeps a refusal" '[ -s "$data/paused" ] && [ $(contacts) = $c ]'
run resume
ok "then the refusal, on purpose" '[ ! -s "$data/paused" ] && [ $(find $lib/Camera -name new.jpg | wc -l) = 1 ]'

# Removing
mirrored; run run
ok "removed once there is a second copy, and only when old" '[ ! -f $cam/PXL_20261101_101010.jpg ] && [ -f $cam/new.jpg ]'

# On my phone
photo "$stay/Family/mum.jpg" m '400 days ago'; photo "$stay/.thumbnails/x.jpg" t '400 days ago'; photo $keep/doc.pdf d '40 days ago'
photo $cam/PXL_20261102_101010.jpg moved '40 days ago'
server '{"mirrorAt":0}'; run run
ok "On my phone is backed up, with its folders" '[ -f "$lib/On my phone/Family/mum.jpg" ] && [ ! -e "$lib/On my phone/.thumbnails" ]'
mv $cam/PXL_20261102_101010.jpg "$stay/"
u=$(copies); mirrored; run run --scheduled
ok "a photo moved there after its backup isn't uploaded again" '[ $(copies) = $u ] && [ ! -e "$lib/On my phone/PXL_20261102_101010.jpg" ] && [ -f $lib/Camera/2026/11/PXL_20261102_101010.jpg ]'
ok "nothing there is removed; Keep still is" '[ -f "$stay/PXL_20261102_101010.jpg" ] && [ -f "$stay/Family/mum.jpg" ] && [ ! -f $keep/doc.pdf ]'
ok "the server is told" '[ "$(phone .staying)" = 2 ] && [ "$(phone .waitingToDelete)" = 1 ] && [ "$(phone .deleted)" = 1 ]'
photo "$stay/old song.mp3" s '400 days ago'; run run --scheduled # its own time is older than the last run
ok "an old file moved there is noticed by the hourly job" '[ -f "$lib/On my phone/old song.mp3" ]'
/bin/sleep 1.1; run run --scheduled # (the file came in the second the last run began)
c=$(contacts); run run --scheduled
ok "with nothing new, the hourly job contacts nobody" '[ $(contacts) = $c ]'
run status
ok "status tells them apart" 'grep -q "1 file(s).* and 3 that stay" /tmp/o'
settings "/tmp/Another name"; mirrored; run run
ok "renaming the folder in the settings doesn't make its files removable" '[ -f "$stay/Family/mum.jpg" ] && [ -f "$stay/PXL_20261102_101010.jpg" ]'
settings ""; run run
ok "nor does turning it off" '[ -f "$stay/Family/mum.jpg" ] && [ -f "$stay/PXL_20261102_101010.jpg" ]'
settings "$stay"; mv "$stay/PXL_20261102_101010.jpg" $cam/; u=$(copies); mirrored; run run
ok "moved back to the camera: removed as usual, not uploaded again" '[ ! -f $cam/PXL_20261102_101010.jpg ] && [ $(copies) = $u ]'
exit $bad
