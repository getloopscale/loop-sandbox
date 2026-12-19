# syntax=docker/dockerfile:1
# Multi-stage build for the LoopSandbox control plane: the API, the worker, the
# sandboxctl admin CLI and the sandbox agent in one image, and, as the target
# firecracker-assets, the files the firecracker driver boots from. Dependencies are vendored (vendor/), so the
# build needs no network access.
# Base images pinned by digest (immutable) — a tag is mutable, a digest is not.
# Refresh with: docker buildx imagetools inspect <ref> | grep Digest
FROM golang:1.26.12-alpine@sha256:d34389256c71ba781b9caf896befc399bc5327885fe91de8d3edf449a6c04b2c AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/api ./cmd/api && \
    CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/worker ./cmd/worker && \
    CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/sandboxctl ./cmd/sandboxctl && \
    CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/lsb-agent ./cmd/lsb-agent && \
    CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/lsb ./cmd/lsb

# What the firecracker driver boots microVMs from, at the versions of scripts/fc-assets.sh and
# checked against their digests: the VMM, the jailer, the guest kernel and a root filesystem
# with this commit's sandbox agent. The chart copies them to the API's pod
# (firecracker.assetsImage). Build it with --target firecracker-assets.
FROM debian:12-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS assets
# ca-certificates is the trust store fc-rootfs.sh copies into the guest, whose base image has none.
RUN apt-get update -q && apt-get install -qy --no-install-recommends e2fsprogs ca-certificates && rm -rf /var/lib/apt/lists/*
ENV LOOPSANDBOX_FC_DIR=/assets
ADD --checksum=sha256:36112969952b0e34fadcfca769d48a55dc22cbba99af17e02bd0e24fc35adc77 \
    https://github.com/firecracker-microvm/firecracker/releases/download/v1.10.1/firecracker-v1.10.1-x86_64.tgz /tmp/firecracker.tgz
ADD --chmod=0644 --checksum=sha256:22847375721aceea63d934c28f2dfce4670b6f52ec904fae19f5145a970c1e65 \
    https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.10/x86_64/vmlinux-5.10.223 /assets/vmlinux.bin
ADD --chmod=0644 --checksum=sha256:040927105bd01b19e7b02cd5da5a9552b428a7f84bd5ffc22ebfce4ddf258a07 \
    https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.10/x86_64/ubuntu-22.04.ext4 /tmp/rootfs.ext4
COPY --from=build /out/lsb-agent /out/lsb-agent
COPY scripts/fc-rootfs.sh /src/scripts/
RUN tar -xzf /tmp/firecracker.tgz -C /tmp && \
    install -m 0755 /tmp/release-v1.10.1-x86_64/firecracker-v1.10.1-x86_64 /assets/firecracker && \
    install -m 0755 /tmp/release-v1.10.1-x86_64/jailer-v1.10.1-x86_64 /assets/jailer && \
    LSB_AGENT_BIN=/out/lsb-agent LSB_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt \
      bash /src/scripts/fc-rootfs.sh /tmp/rootfs.ext4 /assets/rootfs-lsb.ext4

FROM busybox:1.37-musl@sha256:76e21d467a658d1a75691e72c2d0c093473635a8ae3a8eb4f7bd5b26954d5f7f AS firecracker-assets
COPY --from=assets /assets/ /assets/

# The two ext4 tools the firecracker driver runs: mkfs.ext4 for volumes, e2fsck for built
# templates. The final image has no package manager, so they come with their libraries.
FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f AS ext4-tools
RUN apk add -q --no-cache e2fsprogs && \
    mkdir -p /out/lib /out/usr/lib /out/sbin /out/etc && \
    cp /sbin/e2fsck /out/sbin/ && cp /sbin/mke2fs /out/sbin/mkfs.ext4 && cp /etc/mke2fs.conf /out/etc/ && \
    cp -L /lib/ld-musl-x86_64.so.1 /out/lib/ && ln -s ld-musl-x86_64.so.1 /out/lib/libc.musl-x86_64.so.1 && \
    cp -L $(ldd /sbin/e2fsck /sbin/mke2fs | grep -o '/usr/lib/[^ ]*' | sort -u) /out/usr/lib/

FROM gcr.io/distroless/static-debian12:nonroot@sha256:aef9602f8710ec12bde19d593fed1f76c708531bb7aba205110f1029786ead7b
COPY --from=ext4-tools /out/ /
COPY --from=build /out/api /api
COPY --from=build /out/worker /worker
COPY --from=build /out/sandboxctl /sandboxctl
COPY --from=build /out/lsb /lsb
# The agent the container driver runs inside each sandbox.
COPY --from=build /out/lsb-agent /lsb-agent
ENV LOOPSANDBOX_AGENT_BIN=/lsb-agent
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/api"]
