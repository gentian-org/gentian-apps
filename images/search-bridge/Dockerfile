# The tool server of the search bridge (main.go, pages.go): one static binary,
# on an image with nothing else in it but the certificate authorities a page
# is fetched under.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.3-bookworm@sha256:d9b6a1beb9474adc2a1ce842573639b44b2a0dd49b6669f51d3821baf9ec37c9 AS build
ARG TARGETOS
ARG TARGETARCH
ARG IMAGE_TAG=dev
WORKDIR /src
COPY go.mod go.sum *.go ./
RUN go test ./... \
 && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /search-bridge .

FROM scratch
ARG IMAGE_TAG=dev
ENV VERSION=${IMAGE_TAG}
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /search-bridge /search-bridge
USER 65532:65532
EXPOSE 8765
ENTRYPOINT ["/search-bridge"]
