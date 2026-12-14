FROM golang:alpine AS builder

WORKDIR /app
COPY main.go ./

RUN go mod init db-benchmark && go mod tidy && CGO_ENABLED=0 GOOS=linux go build -o benchmark .

FROM alpine:latest
WORKDIR /root/
COPY --from=builder /app/benchmark .

CMD ["./benchmark"]
