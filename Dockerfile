# The scheduler talks to the Docker Engine API over a mounted socket; it needs
# no Docker CLI inside the image. Run it with the socket and its group, e.g.
#
#   docker run -d --name renovate-scheduler \
#     --group-add "$(stat -c %g /var/run/docker.sock)" \
#     -v /var/run/docker.sock:/var/run/docker.sock \
#     -v renovate-scheduler-data:/data \
#     -e BASE_URL=https://renovate.example.com \
#     -e FORGEJO_URL=https://git.example.com \
#     -e OAUTH_CLIENT_ID=... -e OAUTH_CLIENT_SECRET=... \
#     -e RENOVATE_TOKEN=... -e ALLOWED_USERS=alice \
#     -p 8080:8080 renovatebot-scheduler

FROM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/renovatebot-scheduler .

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
RUN apk add --no-cache ca-certificates \
    && adduser -D -u 10001 app \
    && mkdir -p /data && chown app:app /data
COPY --from=build /out/renovatebot-scheduler /usr/local/bin/renovatebot-scheduler
USER app
WORKDIR /data
ENV ADDR=:8080 DATA_DIR=/data
EXPOSE 8080
ENTRYPOINT ["renovatebot-scheduler"]
