# OPC-UA connector (Go, ADR-0011). Build from the repository root:
#   docker build -f connector/opcua/Dockerfile .
FROM golang:1.26-alpine AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /opcua-connector ./cmd/opcua-connector

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /opcua-connector /opcua-connector

# GET /health (and /metrics) on HEALTH_PORT (default 8080).
EXPOSE 8080

ENTRYPOINT ["/opcua-connector"]
