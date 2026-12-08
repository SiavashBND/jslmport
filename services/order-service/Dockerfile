# Build context: repository root (needs shared/go).
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
COPY shared/go/go.mod shared/go/go.sum shared/go/
COPY services/order-service/go.mod services/order-service/go.sum services/order-service/
RUN cd services/order-service && go mod download
COPY shared/go shared/go
COPY services/order-service services/order-service
ARG VERSION=dev
RUN cd services/order-service && go build -ldflags="-s -w" -o /out/server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
COPY --from=build /out/server /server
ENV SERVICE_VERSION=${VERSION}
USER nonroot:nonroot
EXPOSE 8104
ENTRYPOINT ["/server"]
