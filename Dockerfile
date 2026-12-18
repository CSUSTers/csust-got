# build
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS buildenv
ARG TARGETARCH

RUN apk add --no-cache make git tzdata

WORKDIR /go/src/app
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG BRANCH
ARG TAG
ARG VERSION

ENV BRANCH=$BRANCH
ENV TAG=$TAG
ENV VERSION=$VERSION
ENV GOARCH=$TARGETARCH

RUN make deploy


# deploy image
FROM alpine

RUN apk add --no-cache tzdata \
    && addgroup -g 10001 bot \
    && adduser -D -H -u 10001 -G bot -s /sbin/nologin bot \
    && mkdir -p /app/logs /app/data/agent-sessions \
    && chown -R bot:bot /app

COPY --from=ghcr.io/hugefiver/static-ffmpeg:latest /ffmpeg /usr/local/bin/ffmpeg

WORKDIR /app
ENV TZ=Asia/Shanghai
COPY --from=buildenv --chown=bot:bot /go/src/app/got .
COPY --from=buildenv --chown=bot:bot /go/src/app/config.yaml .
COPY --from=buildenv --chown=bot:bot /go/src/app/docs ./docs

VOLUME ["/app/data/agent-sessions"]

USER bot
CMD ["./got"]
