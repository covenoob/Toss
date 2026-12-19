FROM --platform=$BUILDPLATFORM golang:alpine AS builder

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY *.go ./
COPY web/ ./web/

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOARM=${TARGETVARIANT#v} \
    go build -trimpath -ldflags="-s -w" -o /out/toss .

FROM alpine:latest
WORKDIR /app
COPY --from=builder /out/toss /usr/local/bin/toss

ENV PORT=8080 \
    DATA_DIR=/data \
    GRACE_SECONDS=5 \
    IDLE_TTL_MINUTES=120 \
    ENABLE_MDNS=true \
    MDNS_NAME=toss

EXPOSE 8080
VOLUME ["/data"]

ENTRYPOINT ["/usr/local/bin/toss"]
