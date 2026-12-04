# Build from the repository root:
#   docker build -f deploy/acd/Dockerfile -t acd:2 .
FROM golang:1.25-alpine AS build
WORKDIR /src
# Default to the public proxy; pass --build-arg GOPROXY=... on restricted networks.
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/acd ./cmd/acd

FROM alpine:3.22
RUN apk add --no-cache ca-certificates \
    && addgroup -S acd \
    && adduser -S -G acd -h /var/lib/acd acd \
    && mkdir -p /data/blobs \
    && chown -R acd:acd /data
COPY --from=build /out/acd /usr/local/bin/acd
USER acd
EXPOSE 8090
ENV ACD_ADDR=0.0.0.0:8090 \
    ACD_BLOB_DIR=/data/blobs
ENTRYPOINT ["/usr/local/bin/acd"]
CMD ["serve"]
