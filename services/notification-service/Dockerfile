# Build context: repository root (needs shared/go).
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
COPY shared/go/go.mod shared/go/go.sum shared/go/
COPY services/notification-service/go.mod services/notification-service/go.sum services/notification-service/
RUN cd services/notification-service && go mod download
COPY shared/go shared/go
COPY services/notification-service services/notification-service
ARG VERSION=dev
RUN cd services/notification-service && go build -ldflags="-s -w" -o /out/server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
COPY --from=build /out/server /server
ENV SERVICE_VERSION=${VERSION}
USER nonroot:nonroot
EXPOSE 8107
ENTRYPOINT ["/server"]
