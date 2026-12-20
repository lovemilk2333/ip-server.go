# Build a static Linux binary, then copy only the runtime files it needs.
FROM golang:1.27.5-alpine AS build
WORKDIR /src
RUN apk add --no-cache tzdata
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ip-server ./cmd

FROM scratch
WORKDIR /app
COPY --from=build /out/ip-server /app/ip-server
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
EXPOSE 8080
ENTRYPOINT ["/app/ip-server"]
CMD ["-c", "/app/config/config.yaml"]
