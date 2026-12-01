FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -o /out/controller ./cmd/controller
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -o /out/node-agent ./cmd/node-agent

FROM gcr.io/distroless/static:nonroot AS controller
COPY --from=builder /out/controller /controller
ENTRYPOINT ["/controller"]

FROM gcr.io/distroless/static:latest AS node-agent
COPY --from=builder /out/node-agent /node-agent
ENTRYPOINT ["/node-agent"]
