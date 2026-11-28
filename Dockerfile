FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/syncer-server ./cmd/syncer-server
RUN mkdir /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/syncer-server /syncer-server
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV SYNCER_DATA=/data SYNCER_LISTEN=:8080
USER nonroot:nonroot
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/syncer-server", "healthcheck"]
ENTRYPOINT ["/syncer-server"]
CMD ["serve"]
