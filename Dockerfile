# The build stage runs natively and cross-compiles, so multi-architecture builds stay fast.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:fa3d596898d9f126af7c01d14ee7597bab3f39cccf392ef36b69fe77cd681f18 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X github.com/jyotipmishra/nexusstack/internal/cli.Version=${VERSION}" -o /out/nexus ./cmd/nexus
RUN mkdir -p /out/data && chown 10001:10001 /out/data

# No shell or OS packages at runtime, which leaves very little for an attacker to use.
FROM scratch
COPY --from=build /out/nexus /usr/local/bin/nexus
COPY --from=build --chown=10001:10001 /out/data /var/lib/nexus
ENV PATH=/usr/local/bin NEXUS_BIND_MODE=container
USER 10001:10001
VOLUME /var/lib/nexus
EXPOSE 4750 4751
ENTRYPOINT ["/usr/local/bin/nexus"]
CMD ["up"]
