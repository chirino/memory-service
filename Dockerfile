# Build developer frontend
FROM node:26.15.0-alpine@sha256:df75aada7d777a1df91caffb68473c444bd6c9704280d878e6d66b4f638a58d3 AS frontend-builder
WORKDIR /build
COPY frontends/developer/package*.json ./
RUN npm ci
COPY frontends/developer/ ./
RUN npm run build

# Build Go binary
FROM registry.access.redhat.com/ubi9/go-toolset:9.9@sha256:73d40ef321e7988682000288b40c1b1406cd743267ab1653148117ab1a30f1cb AS builder
USER 0
WORKDIR /src
ENV GOTOOLCHAIN=auto
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG GO_BUILD_TAGS="sqlite_fts5 sqlite_json"
ARG VERSION=""
# The build context may lack usable .git metadata (git worktrees, trimmed contexts),
# so VCS stamping stays disabled; otherwise go build fails with "error obtaining VCS status".
RUN CGO_ENABLED=1 go build -buildvcs=false -tags "${GO_BUILD_TAGS}" -ldflags "-X main.Version=${VERSION}" -o /memory-service .

# Runtime image. Keep it glibc-based: sqlite-vec does not compile cleanly against musl
# without extra CFLAGS shims; the static musl build lives in Dockerfile.portable.
FROM registry.access.redhat.com/ubi9/ubi-minimal:latest@sha256:cdad2bb34938366adda32bf0577b401825b78c0f07bcf2bbd3242b684320a5eb
RUN microdnf install -y --nodocs \
    curl-minimal \
    sqlite-libs \
    libstdc++ \
    ca-certificates \
    && microdnf clean all \
    && mkdir -p /app /var/lib/memory-service/tmp \
    && chown -R 10001:10001 /app /var/lib/memory-service \
    && chmod 0700 /var/lib/memory-service/tmp
WORKDIR /app
COPY --from=builder --chown=10001:10001 /memory-service /memory-service
COPY --from=frontend-builder --chown=10001:10001 /build/dist /app/memory-service-developer
COPY --chown=10001:10001 deploy/episodic-policies/ /etc/memory-service/policies/
COPY --chown=10001:10001 deploy/clickhouse/projections/ /etc/memory-service/clickhouse/projections/
ENV MEMORY_SERVICE_DEVELOPER_FRONTEND_DIR=/app/memory-service-developer
ENV MEMORY_SERVICE_POLICY_IMPORT_PATH=/etc/memory-service/policies/
ENV MEMORY_SERVICE_TEMP_DIR=/var/lib/memory-service/tmp
EXPOSE 8080
USER 10001:10001

ENTRYPOINT ["/memory-service", "serve"]
