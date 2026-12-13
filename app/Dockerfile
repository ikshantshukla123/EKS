# ---- build stage ----
FROM golang:1.24-alpine AS build
ARG APP_VERSION=v1
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY static/ ./static/
# The dashboard is compiled in with //go:embed, so static/ must be present here.
RUN go vet ./... && go test ./... && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w -X main.version=${APP_VERSION}" -o /out/app .

# ---- runtime stage: distroless, no shell, runs as non-root (uid 65532) ----
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app"]
