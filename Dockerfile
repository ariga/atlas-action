# Copyright 2021-present The Atlas Authors. All rights reserved.
# This source code is licensed under the Apache 2.0 license found
# in the LICENSE file in the root directory of this source tree.
# syntax=docker/dockerfile:1

ARG ALPINE_VERSION="3.24"

FROM alpine:${ALPINE_VERSION}
COPY LICENSE README.md /
COPY --chmod=001 ./scripts/setup-atlas.sh /usr/local/bin/setup-atlas
ARG TARGETARCH
COPY --chmod=001 ./atlas-action-linux-${TARGETARCH} /usr/local/bin/atlas-action
RUN apk add --update --no-cache --repository=https://dl-cdn.alpinelinux.org/alpine/edge/main \
  'curl>=8.23.0-r0' \
  'libcurl>=8.23.0-r0' \
  'zlib>=1.4-r0' \
  'libcrypto3>=3.5.9-r1' \
  'libssl3>=3.5.9-r1' \
  'musl>=1.2.6-r6' \
  'musl-utils>=1.2.6-r6' \
  'busybox>=1.38.0-r13'
RUN setup-atlas && rm -rf /root/.atlas /tmp/*
WORKDIR /root
VOLUME /root/.atlas
ENTRYPOINT ["/usr/local/bin/atlas-action"]
