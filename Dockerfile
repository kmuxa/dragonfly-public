# oauth2-proxy (:$PORT) → gateway (:7802) → Glance (:8080) or Gatus (:8082).

FROM golang:1.27-alpine AS bridge
WORKDIR /src
COPY bridge/go.mod bridge/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY bridge/ ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOMAXPROCS=2 go build -p 2 -trimpath -ldflags="-s -w" -o /out/bridge .

FROM glanceapp/glance:v0.8.6 AS glance
FROM quay.io/oauth2-proxy/oauth2-proxy:v7.15.5 AS oauth2proxy-upstream
# The upstream binary keeps its debug symbols; nothing needs them at runtime.
FROM alpine:3.24 AS oauth2proxy
RUN apk add --no-cache binutils
COPY --from=oauth2proxy-upstream /bin/oauth2-proxy /oauth2-proxy
RUN strip /oauth2-proxy && /oauth2-proxy --version

# v5.37.0, verified archive: compile the frontend for its authenticated subpath.
# Never rewrite bundled JavaScript while serving requests.
FROM node:22-alpine AS gatus-web
RUN apk add --no-cache curl patch
WORKDIR /src
RUN curl -fsSL https://codeload.github.com/TwiN/gatus/tar.gz/ae605f291928ed9b3bdbe60ae5528cc57631433b -o /tmp/gatus.tar.gz \
 && echo "79145709c1f5328fa01ff472d6c1d083cc8eb1bba90ea2dc6def628e88e3c406  /tmp/gatus.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/gatus.tar.gz --strip-components=1 \
 && rm /tmp/gatus.tar.gz
WORKDIR /src/web/app
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund
COPY build/gatus-prefix.patch /tmp/gatus-prefix.patch
RUN cd /src && patch -p1 < /tmp/gatus-prefix.patch
RUN NODE_OPTIONS=--max-old-space-size=768 npm run build \
 && ! grep -q 'process.env.BASE_URL' ../static/js/app.js

FROM golang:1.27-alpine AS gatus
WORKDIR /src
COPY --from=gatus-web /src/go.mod /src/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY --from=gatus-web /src/ ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOMAXPROCS=2 go build -p 2 -trimpath -ldflags="-s -w" -o /out/gatus .

# A small, one-shot image for the standalone monitoring recipe.
FROM alpine:3.24 AS check-generator
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=bridge /out/bridge ./bridge
COPY config/defaults.env config/gatus.yml config/monitoring*.json ./config/
COPY build/generate-checks.sh ./generate-checks.sh
ENTRYPOINT ["/app/generate-checks.sh"]

FROM alpine:3.24
# Modal needs to install its runtime into the image, so it builds with RUN_AS=root.
ARG RUN_AS=dragonfly
# /app/state seeds the server's state volume, so the runtime user can write it.
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H dragonfly \
 && mkdir -p /app/state && chown dragonfly /app/state
WORKDIR /app
COPY --from=glance /app/glance ./glance
COPY --from=oauth2proxy /oauth2-proxy ./oauth2-proxy
COPY --from=gatus /out/gatus ./gatus
COPY --from=gatus-web /src/LICENSE ./licenses/Gatus-LICENSE
COPY build/GATUS-NOTICE.txt ./licenses/Gatus-NOTICE
COPY build/LUCIDE-LICENSE.txt ./licenses/Lucide-LICENSE
COPY build/INTER-LICENSE.txt ./licenses/Inter-LICENSE
COPY --from=bridge /out/bridge ./bridge
COPY entrypoint.sh ./
COPY config/ ./config/
COPY assets/ ./assets/
# COPY keeps file modes; a private (0600) monitoring.local.json would be
# unreadable by the unprivileged runtime user and stop the container at startup.
RUN chmod -R a+rX /app/config /app/assets
# The version you can always check: VERSION from the repository, and the git
# commit it was built from (install.sh passes REVISION; Render supplies
# RENDER_GIT_COMMIT). Shown in the footer, by ./install.sh --status, and by
# docker inspect. Last, so a new commit rebuilds only this layer.
COPY VERSION ./VERSION
ARG REVISION=""
ARG RENDER_GIT_COMMIT=""
RUN rev="${REVISION:-$RENDER_GIT_COMMIT}"; rev=$(printf '%.7s' "${rev:-unknown}"); \
    version=$(tr -d ' \n' < VERSION); \
    printf '%s (%s)\n' "$version" "$rev" > /app/version \
 && printf '{"version":"%s","revision":"%s","built":"%s"}\n' "$version" "$rev" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > /app/version.json
LABEL org.opencontainers.image.title=Dragonfly \
      org.opencontainers.image.revision=$REVISION

ENV PORT=8000 TZ=Africa/Accra
EXPOSE 8000
USER ${RUN_AS}
ENTRYPOINT ["/app/entrypoint.sh"]
