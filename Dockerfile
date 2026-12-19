# ProjectVault server. Build: docker build -t ghcr.io/pingpongshow/projectvault .
# The build stage runs natively and cross-compiles, so other platforms build fast.
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/projectvault ./cmd/projectvault \
 && for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do \
      os=${t%/*}; arch=${t#*/}; ext=; [ "$os" = windows ] && ext=.exe; \
      CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/downloads/projectvault-$os-$arch$ext ./cmd/projectvault; \
    done

FROM debian:bookworm-slim
LABEL org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.source="https://github.com/pingpongshow/ProjectVault"
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates tini \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/projectvault /usr/local/bin/projectvault
# The same program for other computers, served at /download/. The macOS builds
# made here have no tray (it needs cgo); tray builds for Macs are made on a Mac.
COPY --from=build /out/downloads /usr/local/share/projectvault/downloads
ENV PV_DATA=/data PV_LISTEN=:7700 HOME=/data
VOLUME /data
EXPOSE 7700
USER 99:100
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/projectvault"]
CMD ["serve"]
