# Build context: kubeedge/staging/src/github.com/kubeedge  (must contain api/, mapper-framework/ and webcam/)
#   docker build -f webcam/Dockerfile -t <registry>/webcam-mapper:v1 .
#
# The built-in stream handler links FFmpeg 4.x through goav (cgo), so this is a
# glibc image; builder and runtime use the same Debian release on purpose.
 
ARG GO_VERSION=1.25
FROM golang:${GO_VERSION}-bookworm AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ARG FFMPEG_VERSION=4.1.6
ENV GOPROXY=${GOPROXY} PKG_CONFIG_PATH=/usr/local/lib/pkgconfig
 
RUN apt-get update && apt-get install -y --no-install-recommends \
      bzip2 curl ca-certificates pkg-config yasm \
      libva-dev libx11-dev libvdpau-dev libxext-dev libxcb1-dev libxau-dev libxdmcp-dev \
    && rm -rf /var/lib/apt/lists/*
 
RUN mkdir /ffmpeg && cd /ffmpeg \
    && curl -fsSL https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.bz2 | tar xj --strip-components=1 \
    && ./configure && make -j"$(nproc)" && make install && ldconfig
 
WORKDIR /src
COPY . .
# go.sum is generated here (needs network); commit it after the first build
RUN go mod tidy && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/main ./cmd
 
# collect the shared libraries the binary needs (everything except glibc itself)
RUN mkdir /deps && ldd /out/main | awk '/=> \//{print $3}' \
      | grep -vE '/(libc|libm|libdl|libpthread|librt|ld-linux[^/]*)\.so' \
      | xargs -r -I{} cp -L {} /deps/
 
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder /deps/ /usr/local/lib/mapper-deps/
ENV LD_LIBRARY_PATH=/usr/local/lib/mapper-deps
COPY --from=builder /out/main /kubeedge/main
