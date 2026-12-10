# Build context: repository root (needs shared/go).
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
COPY shared/go/go.mod shared/go/go.sum shared/go/
COPY services/payment-service/go.mod services/payment-service/go.sum services/payment-service/
RUN cd services/payment-service && go mod download
COPY shared/go shared/go
COPY services/payment-service services/payment-service
ARG VERSION=dev
RUN cd services/payment-service && go build -ldflags="-s -w" -o /out/server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
COPY --from=build /out/server /server
ENV SERVICE_VERSION=${VERSION}
USER nonroot:nonroot
EXPOSE 8105
ENTRYPOINT ["/server"]
