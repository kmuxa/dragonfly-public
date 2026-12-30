# Dragonfly Files' sync service: rclone and a small Python job runner.
# Built by deploy/server/compose.yml (profile "files"). See docs/files.md.
FROM rclone/rclone:1.76.1 AS rclone

FROM alpine:3.24
RUN apk add --no-cache python3 ca-certificates tzdata
COPY --from=rclone /usr/local/bin/rclone /usr/local/bin/rclone
WORKDIR /app
COPY dragonfly_files.py sync_engine.py files_control.py whatsapp_export.py ./
# install.sh runs it as your user, so it can keep rclone.conf's tokens fresh.
ENV FILES_CONFIG_DIR=/config FILES_STATE_DIR=/state RCLONE_CONFIG=/config/rclone.conf \
    RCLONE_CACHE_DIR=/cache XDG_CACHE_HOME=/cache HOME=/tmp PYTHONUNBUFFERED=1
# New named volumes copy these folders, so any user can write them.
RUN mkdir -p /state /cache /config && chmod 1777 /state /cache \
 && rclone version >/dev/null && python3 -c "import dragonfly_files"
EXPOSE 8080 8081
ENTRYPOINT ["python3", "/app/dragonfly_files.py"]
CMD ["run"]
