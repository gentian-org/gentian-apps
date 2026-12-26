# The home bridge (main.go): one static binary, on an image with nothing else
# in it but the certificate authorities it checks the outside services with.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.3-bookworm@sha256:d9b6a1beb9474adc2a1ce842573639b44b2a0dd49b6669f51d3821baf9ec37c9 AS build
ARG TARGETOS
ARG TARGETARCH
ARG IMAGE_TAG=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN go vet ./... \
 && go test ./... \
 && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /home-bridge .

FROM scratch
ARG IMAGE_TAG=dev
ENV VERSION=${IMAGE_TAG}
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /home-bridge /home-bridge
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/home-bridge"]
