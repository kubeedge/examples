ARG GO_VERSION=1.25
FROM golang:${GO_VERSION}-bookworm AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY . .
# go.sum is generated here; commit it after the first build
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/webcam-controller .
 
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/webcam-controller /webcam-controller
ENTRYPOINT ["/webcam-controller"]

