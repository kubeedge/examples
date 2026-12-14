ARG GO_VERSION=1.25
FROM golang:${GO_VERSION}-bookworm AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY . .
# go.sum is generated here; commit it after the first build
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/webcam-alert .
 
# runs as root: it appends to events.jsonl on a hostPath
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/webcam-alert /webcam-alert
ENTRYPOINT ["/webcam-alert"]

