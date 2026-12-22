FROM docker.io/library/golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -o /out/buoy ./cmd/buoy

FROM docker.io/library/alpine:3.21

RUN apk add --no-cache ca-certificates podman
COPY --from=builder /out/buoy /usr/local/bin/buoy

ENTRYPOINT ["buoy"]
