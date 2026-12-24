# Pinned to the multi-arch index digest; Dependabot keeps it current. Cross-compiles, so no emulation is needed.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/incident-bot . && mkdir /out/data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/incident-bot /usr/bin/incident-bot
COPY --from=build --chown=10001:10001 /out/data /data
ENV PATH=/usr/bin
WORKDIR /data
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["incident-bot"]
