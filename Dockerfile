# Base images are pinned by digest; Dependabot updates them weekly.
FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /ioxide ./cmd/ioxide

FROM alpine:3@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
RUN apk add --no-cache ca-certificates && adduser -D -h /data ioxide
COPY --from=build /ioxide /usr/local/bin/ioxide
USER ioxide
# Credentials are stored under $XDG_CONFIG_HOME/ioxide/auth.json.
ENV XDG_CONFIG_HOME=/data
VOLUME /data
EXPOSE 8081
ENTRYPOINT ["ioxide"]
CMD ["-listen", "0.0.0.0:8081", "serve"]
