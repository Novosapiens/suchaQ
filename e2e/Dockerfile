# Images for the end-to-end test. Build context: the repo root.

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/suchaq . && CGO_ENABLED=0 go build -o /out/driver ./e2e/driver

# A build image for docker-backend steps: a shell, suchaq and the test step's script.
FROM alpine:3.22 AS tools
COPY --from=build /out/suchaq /usr/local/bin/suchaq
COPY e2e/e2e-unit /usr/local/bin/e2e-unit

# A local-backend agent: steps run as processes in this container, so it holds
# git and plugin-git (for the clone step), suchaq and the test step's script.
FROM woodpeckerci/plugin-git:2.12.1 AS plugin-git
FROM woodpeckerci/woodpecker-agent:v3.21.0-alpine AS agent-local
# A test image: the newest git is what we want.
# hadolint ignore=DL3018
RUN apk add --no-cache git git-lfs
COPY --from=plugin-git /bin/plugin-git /usr/local/bin/plugin-git
COPY --from=build /out/suchaq /usr/local/bin/suchaq
COPY e2e/e2e-unit /usr/local/bin/e2e-unit

FROM alpine:3.22 AS driver
COPY --from=build /out/driver /usr/local/bin/driver
ENTRYPOINT ["/usr/local/bin/driver"]
