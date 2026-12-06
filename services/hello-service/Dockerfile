# Build context: repository root (needs shared/go).
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
COPY shared/go/go.mod shared/go/go.sum shared/go/
COPY services/hello-service/go.mod services/hello-service/go.sum services/hello-service/
RUN cd services/hello-service && go mod download
COPY shared/go shared/go
COPY services/hello-service services/hello-service
ARG VERSION=dev
RUN cd services/hello-service && go build -ldflags="-s -w" -o /out/server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
COPY --from=build /out/server /server
ENV SERVICE_VERSION=${VERSION}
USER nonroot:nonroot
EXPOSE 8100
ENTRYPOINT ["/server"]
