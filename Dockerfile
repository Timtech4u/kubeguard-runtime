FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY api ./api
COPY internal ./internal
COPY cmd ./cmd
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/kubeguard ./cmd/manager

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/kubeguard /kubeguard
USER 65532:65532
EXPOSE 8443
ENTRYPOINT ["/kubeguard"]
