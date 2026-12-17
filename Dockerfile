# Build a static binary, then copy it into a minimal image that runs as non-root.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/nexus ./cmd/nexus

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/nexus /nexus
EXPOSE 8000 9000
# Backends and every other setting come from NEXUS_* environment variables or flags.
ENV NEXUS_ADMIN_LISTEN=:9000
ENTRYPOINT ["/nexus"]
