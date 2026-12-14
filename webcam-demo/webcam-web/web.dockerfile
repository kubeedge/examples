ARG GO_VERSION=1.25
FROM golang:${GO_VERSION}-bookworm AS build
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY . .
# hls.js plays the live view in browsers without native HLS (everything but Safari).
# Skipped if static/hls.min.js is already there (offline build: put the file there yourself).
ARG HLSJS_URL=https://cdn.jsdelivr.net/npm/hls.js@1.5.8/dist/hls.min.js
RUN [ -s static/hls.min.js ] || curl -fsSL -o static/hls.min.js "$HLSJS_URL"
# go.sum is generated here; commit it after the first build
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/webcam-web .

# runs as root: it writes screenshots to a hostPath
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/webcam-web /webcam-web
ENTRYPOINT ["/webcam-web"]
