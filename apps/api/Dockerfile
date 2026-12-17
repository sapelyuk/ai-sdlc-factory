# Build stage
FROM golang:1.27.1-alpine AS builder

WORKDIR /app

# Copy go mod files first for caching
COPY apps/api/go.mod apps/api/go.sum ./
RUN go mod download

# Copy source code
COPY apps/api/ .
COPY packages/contracts/schemas /app/packages/contracts/schemas
COPY packages/contracts/state-machine /app/packages/contracts/state-machine

# Build
RUN CGO_ENABLED=0 GOOS=linux go build -o /api-server ./cmd/api-server/
RUN CGO_ENABLED=0 GOOS=linux go build -o /seed ./cmd/seed/

# Runtime stage
FROM alpine:3.20

RUN addgroup -S appgroup && adduser -S appuser -G appgroup

WORKDIR /app

COPY --from=builder /api-server /app/api-server
COPY --from=builder /seed /app/seed
COPY packages/contracts/schemas /app/packages/contracts/schemas
COPY packages/contracts/state-machine /app/packages/contracts/state-machine
COPY packages/ontology/slp /app/packages/ontology/slp
COPY catalog/roles /app/catalog/roles

RUN chown -R appuser:appgroup /app

USER appuser

EXPOSE 8000

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --no-verbose --tries=1 --spider http://localhost:8000/healthz || exit 1

CMD ["/app/api-server"]
