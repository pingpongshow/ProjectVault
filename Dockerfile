# ProjectVault server. Build: docker build -t ghcr.io/pingpongshow/projectvault .
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/projectvault ./cmd/projectvault \
 && for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do \
      os=${t%/*}; arch=${t#*/}; ext=; [ "$os" = windows ] && ext=.exe; \
      CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w" -o /out/pvault/pvault-$os-$arch$ext ./cmd/pvault; \
    done

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates tini \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/projectvault /usr/local/bin/projectvault
# The pvault downloads for other computers, served at /download/.
COPY --from=build /out/pvault /usr/local/share/projectvault/pvault
ENV PV_DATA=/data PV_LISTEN=:7700 HOME=/data
VOLUME /data
EXPOSE 7700
USER 99:100
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/projectvault"]
CMD ["serve"]
