# Stage 1: Build binary
FROM golang:1.24-alpine AS builder

WORKDIR /app
RUN apk add --no-cache git ca-certificates tzdata

ENV GOTOOLCHAIN=auto

COPY . .
RUN go mod tidy
RUN CGO_ENABLED=0 GOOS=linux go build -o /bot main.go

# Stage 2: Minimal runtime image
FROM alpine:3.20

WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /bot /app/bot

EXPOSE 8080
CMD ["/app/bot"]
