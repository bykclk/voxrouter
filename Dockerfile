FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/voxrouter ./cmd/voxrouter

FROM alpine:3
# ffprobe gives exact durations for formats not parsed natively (WAV, Ogg and MP4 are).
RUN apk add --no-cache ca-certificates ffmpeg
WORKDIR /app
COPY --from=build /out/voxrouter /usr/local/bin/voxrouter
VOLUME ["/app/data"]
EXPOSE 8080
ENTRYPOINT ["voxrouter"]
CMD ["-config", "/app/voxrouter.yaml"]
