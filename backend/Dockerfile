FROM golang:1.26-alpine AS builder

RUN apk update && apk add --no-cache git ca-certificates

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o main ./cmd/api/main.go

FROM alpine:latest
RUN apk --no-cache add ca-certificates tzdata && adduser -D -H -u 10001 appuser

WORKDIR /app

COPY --from=builder --chown=appuser:appuser /app/main .

COPY --from=builder --chown=appuser:appuser /app/migrations ./migrations

USER appuser

EXPOSE 8081

CMD ["./main"]