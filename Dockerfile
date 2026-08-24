FROM golang:1.22-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/repolica ./cmd/repolica

FROM alpine:3.20

RUN apk add --no-cache ca-certificates git \
    && addgroup -S -g 65532 repolica \
    && adduser -S -D -u 65532 -G repolica repolica \
    && mkdir -p /etc/repolica /home/repolica /var/lib/repolica/data \
    && chown -R repolica:repolica /home/repolica /var/lib/repolica

COPY --from=build /out/repolica /usr/local/bin/repolica

ENV HOME=/home/repolica
WORKDIR /var/lib/repolica
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/repolica"]
