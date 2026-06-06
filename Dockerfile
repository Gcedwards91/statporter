FROM golang:1.22-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o statporter ./cmd/statporter

FROM gcr.io/distroless/static-debian12
LABEL maintainer="George Edwards gcedwards91@gmail.com"
LABEL description="Custom Prometheus exporter for Kubernetes container metrics."
COPY --from=builder /app/statporter /statporter
EXPOSE 9800
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD ["/statporter", "-healthcheck"]
ENTRYPOINT ["/statporter"]
