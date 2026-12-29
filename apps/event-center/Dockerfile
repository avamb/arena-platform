# syntax=docker/dockerfile:1.7
# ============================================================
# arena_new — event-center production image (WEB-0)
# ============================================================
# Stage 1: build — deterministic npm ci + vite build.
#   - Uses Node 20 LTS on Alpine for minimal build image.
#   - Source maps are disabled by default (VITE_ENABLE_SOURCEMAPS != "true").
#   - The build embeds VITE_API_BASE_URL at bundle time; pass it as a
#     build argument so the container is not locked to a single API host.
#     Runtime API-base configuration: see §Runtime Configuration below.
#
# Stage 2: runtime — nginx:1.27-alpine serving /usr/share/nginx/html.
#   - Non-root: runs as the built-in nginx (uid=101) user.
#   - Listens on port 8080 (no CAP_NET_BIND_SERVICE needed).
#   - SPA fallback, immutable cache headers, /health endpoint.
#   - No source, no node_modules, no secrets in the final image.
#
# § Runtime Configuration
#   VITE_API_BASE_URL is baked into the JS bundle at build time by Vite.
#   Never embed credentials or secrets via VITE_* — they become public.
#   Set it to the public-facing URL of arena-api (e.g. https://api.example.com).
#   The nginx container itself needs no environment at runtime.
#
# § Build arguments
#   VITE_API_BASE_URL  — backend API base URL (required; no trailing slash)
#   VITE_ENABLE_SOURCEMAPS — set to "true" to generate .map files (CI only)
#   VITE_FEATURE_WIZARD — "1" (the default) shows "Create event"; "0" is the rollback
#   VITE_ANALYTICS — "1" sends screen and step events to POST /v1/me/t (spec 50); "0" (the default) sends nothing
#
# ============================================================

ARG VITE_API_BASE_URL
ARG VITE_ENABLE_SOURCEMAPS=false
ARG VITE_FEATURE_WIZARD=1
ARG VITE_ANALYTICS=0

# ---- Stage 1: build ----
FROM node:20-alpine AS build

WORKDIR /app

# The shared editor library (spec 44, RT-10). event-center depends on it as
# "@arena/rich-editor": "file:../rich-editor", which from /app is /rich-editor.
# npm ci links it and needs only its package.json there, so the manifests of
# both packages come first and every dependency layer is built from them alone:
# a change to the editor sources (or to the event center sources) never
# reinstalls anything.
COPY apps/rich-editor/package.json apps/rich-editor/package-lock.json /rich-editor/
COPY apps/event-center/package.json apps/event-center/package-lock.json ./

RUN npm ci --no-audit --no-fund
RUN npm --prefix /rich-editor ci --no-audit --no-fund

# The editor sources, only now: the link needs the built dist/ (the types and
# the ESM bundle) before tsc and vite of the event center run.
COPY apps/rich-editor/ /rich-editor/
RUN npm --prefix /rich-editor run build

# The seat map core of the widget (pure TypeScript, no Svelte): pan and zoom, the decor
# sanitizer and the geometry types (types.ts imports the consent and mailing tick types, so
# consent.ts, marketing.ts, their i18n files and money.ts come along). The seat manager
# imports it through the @seatmap alias, which from /app is /widget/src.
COPY apps/widget/src/types.ts /widget/src/types.ts
COPY apps/widget/src/lib/pan-zoom.ts apps/widget/src/lib/svg-sanitize.ts apps/widget/src/lib/consent.ts apps/widget/src/lib/consentI18n.ts apps/widget/src/lib/marketing.ts apps/widget/src/lib/money.ts apps/widget/src/lib/marketingI18n.ts apps/widget/src/lib/seat-card.ts apps/widget/src/lib/seat-card.css /widget/src/lib/

# The shared analytics tracker (spec 50, 4.1): one TypeScript source, imported through the @arena-track alias,
# which from /app is /packages/arena-track/src.
COPY packages/arena-track/src/index.ts /packages/arena-track/src/index.ts

# Copy the OpenAPI TypeScript declarations (type-only; needed by tsc).
COPY apps/backend/openapi/clients/ts/ /openapi-clients/ts/

# Copy the rest of the event-center source.
COPY apps/event-center/ ./

# Rewrite the @openapi alias to point to the copied declarations.
# The tsconfig.app.json paths and vite.config.ts alias both resolve
# relative to the event-center directory; since we copied them to
# /openapi-clients/ts we need to update vite.config.ts and tsconfig.
# Simpler: create a symlink inside the working directory.
RUN mkdir -p ../backend/openapi/clients && \
    ln -s /openapi-clients/ts ../backend/openapi/clients/ts

ARG VITE_API_BASE_URL
ARG VITE_ENABLE_SOURCEMAPS=false
ARG VITE_FEATURE_WIZARD=1
ARG VITE_ANALYTICS=0
ENV VITE_API_BASE_URL=${VITE_API_BASE_URL}
ENV VITE_ENABLE_SOURCEMAPS=${VITE_ENABLE_SOURCEMAPS}
ENV VITE_FEATURE_WIZARD=${VITE_FEATURE_WIZARD}
ENV VITE_ANALYTICS=${VITE_ANALYTICS}

RUN npm run build

# ---- Stage 2: runtime ----
FROM nginx:1.27-alpine AS runtime

# Remove the default nginx configuration.
RUN rm /etc/nginx/conf.d/default.conf

# nginx configuration and the security headers it includes in every
# location. The CSP's connect-src names the API, so the build argument is
# baked in here as well (same approach as apps/tickets-page).
ARG VITE_API_BASE_URL
ENV API_ORIGIN=${VITE_API_BASE_URL}
RUN mkdir -p /etc/nginx/snippets
COPY apps/event-center/nginx.conf.template /tmp/nginx.conf.template
COPY apps/event-center/security-headers.conf.template /tmp/security-headers.conf.template
COPY apps/event-center/security-headers-tg.conf.template /tmp/security-headers-tg.conf.template
RUN test -n "${API_ORIGIN}" \
    && sed "s|__API_ORIGIN__|${API_ORIGIN}|g" /tmp/nginx.conf.template > /etc/nginx/conf.d/arena-event-center.conf \
    && sed "s|__API_ORIGIN__|${API_ORIGIN}|g" /tmp/security-headers.conf.template > /etc/nginx/snippets/security-headers.conf \
    && sed "s|__API_ORIGIN__|${API_ORIGIN}|g" /tmp/security-headers-tg.conf.template > /etc/nginx/snippets/security-headers-tg.conf \
    && rm /tmp/nginx.conf.template /tmp/security-headers.conf.template /tmp/security-headers-tg.conf.template

# Copy the built static assets from the build stage.
COPY --from=build /app/dist /usr/share/nginx/html

# nginx:alpine runs the master as root but workers as 'nginx' (uid=101).
# To run entirely non-root we need to:
#   1. Change ownership of runtime directories to the nginx user.
#   2. Write the PID file to a location the nginx user can write.
#   3. Set USER nginx so the container starts with uid=101.
RUN chown -R nginx:nginx \
        /var/cache/nginx \
        /var/log/nginx \
        /etc/nginx/conf.d && \
    touch /var/run/nginx.pid && \
    chown nginx:nginx /var/run/nginx.pid

USER nginx

EXPOSE 8080

# Healthcheck using wget (available in nginx:alpine).
HEALTHCHECK \
    --interval=30s \
    --timeout=5s \
    --start-period=5s \
    --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://127.0.0.1:8080/health || exit 1
