FROM golang:1.27.3-bookworm

ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -o /out/gateway ./cmd/gateway \
    && CGO_ENABLED=0 go build -o /out/mockupstream ./cmd/mockupstream
COPY assets ./assets
EXPOSE 8080 8081 18081
ENTRYPOINT ["/out/gateway"]
