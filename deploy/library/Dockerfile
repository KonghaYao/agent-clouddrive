FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY core ./core
COPY internal/domain ./internal/domain
COPY internal/libraryhttp ./internal/libraryhttp
COPY internal/librarymcp ./internal/librarymcp
COPY cmd/library ./cmd/library
RUN CGO_ENABLED=0 go build -trimpath -o /library ./cmd/library
FROM debian:bookworm-slim
RUN mkdir /data && chown 65532:65532 /data
COPY --from=build /library /usr/local/bin/library
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/library"]
