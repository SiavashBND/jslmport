# Build context: repository root (needs shared/go).
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
COPY shared/go/go.mod shared/go/go.sum shared/go/
COPY services/provider-engine/go.mod services/provider-engine/go.sum services/provider-engine/
RUN cd services/provider-engine && go mod download
COPY shared/go shared/go
COPY services/provider-engine services/provider-engine
ARG VERSION=dev
RUN cd services/provider-engine && go build -ldflags="-s -w" -o /out/server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
COPY --from=build /out/server /server
ENV SERVICE_VERSION=${VERSION}
USER nonroot:nonroot
EXPOSE 8106
ENTRYPOINT ["/server"]
