# ── Stage 1: build ────────────────────────────────────────────────────────────
# The build stage runs on the BUILD machine's platform: its output (dist/client) is static
# files, identical for every architecture. Building it under QEMU for linux/arm64 on CI's x64
# runners made rolldown/oxc fall back to their WebAssembly bindings, which failed on this
# project's JSX ("The HTML provided is malformed", 2026-11-06). Only the serve stage is arm64.
FROM --platform=$BUILDPLATFORM node:26-alpine AS build

WORKDIR /app

COPY package.json package-lock.json ./
RUN npm ci

COPY . .
# `vite build` PRERENDERS the document (src/Document.tsx) into dist/client/index.html, with the
# runtime-config placeholders the entrypoint below replaces. The output is dist/client, not
# dist: @solidjs/vite-plugin pins its environment outputs (dist/client, dist/server).
RUN npm run build

# ── Stage 2: serve (Static Web Server) ────────────────────────────────────────
# Base image switched from nginx to Static Web Server (SWS). We use the
# `-alpine` variant of the `joseluisq/static-web-server:2` line because the
# runtime entrypoint below needs a shell + sed + find to inject deploy-time
# env vars into index.html. (The scratch `:2` image is just the binary with
# no shell, so it can't perform runtime templating.)
FROM joseluisq/static-web-server:2-alpine AS serve

# The alpine image is rootless (`sws` user) by default. We run as root to
# match the previous nginx behaviour: bind port 80 and let the entrypoint
# rewrite files under the web root at container start.
USER root

# SWS TOML config — equivalent to the former nginx server block.
#   * port 80, IPv6 dual-stack, web root /public
#   * page-fallback → SPA client-side routing (serves index.html with 200
#     for unknown paths, replacing nginx `try_files $uri $uri/ /index.html`)
#   * Cache-Control via [advanced.headers]: SWS applies matching header
#     entries IN ORDER and later ones overwrite earlier (see custom_headers.rs
#     `headers_mut().insert`). So the broad `**` no-cache rule is applied
#     first, then `/assets/**` overrides it with an immutable long cache —
#     mirroring the nginx `location /` vs `location /assets/` split.
RUN printf '%s\n' \
  '[general]' \
  'host = "::"' \
  'port = 80' \
  'root = "/public"' \
  'log-level = "info"' \
  '# /health: 200 with no log line (SWS built-in). public/healthz is the static twin the' \
  '# Envoy health check can probe without a 404 WARN every 10s.' \
  'health = true' \
  '# SPA fallback: serve index.html (HTTP 200) for unknown client routes.' \
  'page-fallback = "/public/index.html"' \
  '# Custom Cache-Control is defined below; disable the built-in heuristics.' \
  'cache-control-headers = false' \
  '# Compression belongs to THIS LAYER, at the default level and NOT at brotli 11 (`best`).' \
  '#' \
  '# `compression = true` is already the default; it is written out because the paragraph below' \
  '# needs somewhere to live. What is deliberately ABSENT is the level.' \
  '#' \
  '# SWS compresses per REQUEST, so its default level is a low fixed effort, about' \
  '# `brotli --quality 4`: 4833 bytes for a document that quality 11 takes to 3977, and LOSING to' \
  '# its own gzip (4879) on two of three files. `best` closes that ~15% gap on the wire.' \
  '#' \
  '# It costs MEMORY, not CPU, and the container is where that lands. Eight concurrent brotli-11' \
  '# compressions of one 290 kB chunk take the server to 201 MB peak RSS against 37 MB at the' \
  '# default level; the pod limit is 256Mi (charts/values), so a first page load that fetches' \
  '# several chunks at once OOM-kills the pod (exit 137). The CDN in front amortises the CPU but' \
  '# not the peak, because the peak is concurrent rather than repeated.' \
  '#' \
  '# So the wire keeps the default level and the ~15% is what that costs. Three ways to buy it' \
  '# back, none free: raise the pod memory limit (RAM on every pod, for bytes on a few requests),' \
  '# precompress at build time (`.br`/`.gz` siblings plus `compression-static = true`; dist is' \
  '# the bundle and nothing else, so it has none), or put a compressing cache in front. Do not' \
  '# simply set the level to best.' \
  'compression = true' \
  '' \
  '[advanced]' \
  '' \
  '# App shell / HTML / client routes: never cache (former nginx `location /`).' \
  '[[advanced.headers]]' \
  'source = "**"' \
  '[advanced.headers.headers]' \
  'Cache-Control = "no-cache, no-store, must-revalidate"' \
  'Pragma = "no-cache"' \
  '# A view link carries its reference in the address of the page. Nothing the page loads or' \
  '# links to may learn that address: no Referer header is ever sent. (The document says the' \
  '# same in a <meta>, src/Document.tsx.) Later blocks replace Cache-Control only, so this' \
  '# header stays on every response.' \
  'Referrer-Policy = "no-referrer"' \
  'X-Content-Type-Options = "nosniff"' \
  '' \
  '# Hashed build assets: cache for a year, immutable. Applied after the' \
  '# catch-all above so it overrides Cache-Control for /assets/* only.' \
  '[[advanced.headers]]' \
  'source = "/assets/**"' \
  '[advanced.headers.headers]' \
  'Cache-Control = "public, max-age=31536000, immutable"' \
  '' \
  '# Un-hashed files under /assets (the public/ copies: the icon and the subset icon font).' \
  '# Their names never change, so they must revalidate; applied after /assets/** so it' \
  '# overrides the immutable rule for these paths.' \
  '[[advanced.headers]]' \
  'source = "/assets/{icons,fonts}/**"' \
  '[advanced.headers.headers]' \
  'Cache-Control = "public, max-age=3600, must-revalidate"' \
  '' \
  '# The health probe must never be cached: a cached 200 would mask a dead pod.' \
  '[[advanced.headers]]' \
  'source = "/healthz"' \
  '[advanced.headers.headers]' \
  'Cache-Control = "no-cache, no-store, must-revalidate"' \
  > /etc/sws.toml

# Entrypoint: inject deploy-time config into index.html (and rewrite absolute
# paths when served under a sub-path), then hand off to SWS. The three
# placeholders are the contents of the `<meta name="app-…">` tags that
# src/Document.tsx writes and src/config.ts reads.
RUN printf '%s\n' \
  '#!/bin/sh' \
  'BACKEND_URL="${BACKEND_URL:-}"' \
  'ROOT_PATH="${ROOT_PATH:-}"' \
  '# Where the AWS DCV Web Client SDK is served (README.md, "The DCV Web Client SDK").' \
  '# Unset: /dcv, which is /public/dcv in this image when the operator mounts the SDK there.' \
  'DCV_SDK_PATH="${DCV_SDK_PATH:-}"' \
  'sed -i "s|__BACKEND_URL_PLACEHOLDER__|${BACKEND_URL}|g" /public/index.html' \
  'sed -i "s|__ROOT_PATH_PLACEHOLDER__|${ROOT_PATH}|g" /public/index.html' \
  'sed -i "s|__DCV_SDK_PATH_PLACEHOLDER__|${DCV_SDK_PATH}|g" /public/index.html' \
  'if [ -n "$ROOT_PATH" ]; then' \
  '  sed -i "s|src=\"/|src=\"${ROOT_PATH}/|g" /public/index.html' \
  '  sed -i "s|href=\"/|href=\"${ROOT_PATH}/|g" /public/index.html' \
  '  # Rewrite absolute-path url() refs in compiled CSS so font/image' \
  '  # files in public/ (which Vite leaves as `url(/assets/...)`) match' \
  '  # the gateway PathPrefix. Vite outputs unquoted url(/...) so a' \
  '  # single literal sed is enough.' \
  '  find /public/assets -name "*.css" -exec sed -i "s|url(/|url(${ROOT_PATH}/|g" {} +' \
  'fi' \
  'exec static-web-server --config-file /etc/sws.toml' \
  > /entrypoint.sh && chmod +x /entrypoint.sh

COPY --from=build /app/dist/client /public
# `.vite/manifest.json` is an INPUT to the prerender pass, not an asset (nothing
# requests it at runtime). Removed, so what is served is exactly the client bundle, which
# the bundle-hash check after a deploy assumes.
# The build manifest is for tooling, not for browsers.
RUN rm -rf /public/.vite

EXPOSE 80
ENTRYPOINT ["/entrypoint.sh"]
