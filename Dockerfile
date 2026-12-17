FROM golang:1.25-alpine AS builder
WORKDIR /app

RUN apk add --no-cache ca-certificates

COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o relayguard .

FROM alpine:3.21
WORKDIR /app

RUN apk add --no-cache ca-certificates tzdata && mkdir -p /data

COPY --from=builder /app/relayguard /app/relayguard

ENV PORT=8080
ENV RELAYGUARD_STATE_FILE=/data/relayguard_state.json

EXPOSE 8080
VOLUME ["/data"]

CMD ["/app/relayguard"]