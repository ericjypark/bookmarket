# syntax=docker/dockerfile:1.7

FROM golang:1.25-alpine AS builder
WORKDIR /workspace/services/core

COPY services/core/go.mod services/core/go.sum ./
RUN go mod download

COPY services/core ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/bookmarket-core ./cmd/bookmarket-core

FROM alpine:3.21 AS runner
RUN apk add --no-cache ca-certificates \
    && addgroup -S bookmarket \
    && adduser -S -G bookmarket -H -s /sbin/nologin bookmarket

COPY --from=builder /out/bookmarket-core /usr/local/bin/bookmarket-core

USER bookmarket
EXPOSE 8080

ENTRYPOINT ["bookmarket-core"]
