# Copyright 2026 Revington
# SPDX-License-Identifier: Apache-2.0
#
# Container images of Ruralz Gateway, ghcr.io/ravindu-rev/ruralzd, and
# Ruralz Control, ghcr.io/ravindu-rev/ruralz-control
# (docs/engineering/04-release-versioning-and-compatibility.md, "Release
# artifacts" and "Packaging and audit"), one final stage each: released
# linux binaries on an empty base, with only the CA bundle taken from a
# digest-pinned golang:1.27.5-bookworm stage
# (docs/engineering/01-tech-stack-and-libraries.md, "Static builds" and
# "CI tooling"), whose literal FROM line Dependabot's docker updates move.
# `make release-dry-run` builds both from the repository root once it has
# left dist/linux_<arch>/ and dist/notices/<binary>_linux_<arch>/:
#
#   docker buildx build --no-cache -f deploy/container/Dockerfile --target <image> \
#     --platform linux/amd64,linux/arm64 --provenance=false --sbom=false \
#     --build-arg SOURCE_DATE_EPOCH=<commit time> \
#     --build-arg VERSION=<version> --build-arg COMMIT=<full commit> \
#     --output type=oci,dest=dist/image/<image>,tar=false,rewrite-timestamp=true .
#
# Dockerfile.dockerignore limits the context to those inputs and LICENSE.
# Nothing runs on the target platform, so a multi-platform build needs no
# emulation. rewrite-timestamp lowers a file's time to SOURCE_DATE_EPOCH and
# never raises it, so every file an image holds is written after the commit:
# those of dist/ are built from it, and the certs stage writes the others,
# the CA bundle and LICENSE copied anew rather than kept with the time of
# the base image, which differs between its platform variants, or of the
# checkout, which may be older than the commit. --no-cache keeps out the
# layers of an earlier commit's build, which hold that commit's time. So a
# rebuild of the commit, from any checkout and on either build platform,
# gives the same image digests, and the audit holds every file to the
# commit time.
# Each image holds, for its binaries, ruralzd in the one and ruralz-control,
# ruralz and ruralz-control-kube in the other,
#
#   /usr/local/bin/<binary>                        the released binary
#   /usr/share/doc/<binary>/LICENSE                the repository LICENSE
#   /usr/share/doc/<binary>/NOTICE                 the artifact NOTICE (depgate)
#   /usr/share/doc/<binary>/THIRD_PARTY_LICENSES   the binary's (depgate); the
#                                                  entrypoint's also has the
#                                                  CA bundle's (MPL-2.0)
#   /etc/ssl/certs/ca-certificates.crt             the CA bundle
#   /var/lib/ruralz                                the data directory, 0700
#
# and every other directory at 0755, owned by root, so user and group
# 65532, as which it runs, never root, can reach the files. Set
# RURALZ_CONFIG; give a ruralzd container a stop grace period above the
# 30 s Drain exit bound (target). The ruralz-control image carries the
# ruralz CLI because `ruralz control join` and `ruralz control serve` run
# in the pods of Ruralz Control, and ruralz-control-kube, the helper of
# deploy/helm, because it runs only there: no archive holds it.

# The CA bundle, its notice, LICENSE, the directories and the data directory
# are the same on every platform, so this stage runs on the build platform.
# The notice names the package's source in Debian's snapshot archive, which
# keeps every version: sources.debian.org has none of the security suite,
# from which the image takes the package.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS certs
ARG TARGETARCH
COPY dist/notices/ruralzd_linux_${TARGETARCH}/THIRD_PARTY_LICENSES /work/notices/ruralzd
COPY dist/notices/ruralz-control_linux_${TARGETARCH}/THIRD_PARTY_LICENSES /work/notices/ruralz-control
COPY LICENSE /work/checkout/LICENSE
RUN set -eu; \
    version="$(dpkg-query --showformat='${Version}' --show ca-certificates)"; \
    mkdir -p /work/licenses; \
    for image in ruralzd ruralz-control; do \
      { \
        cat "/work/notices/$image"; \
        printf '\n%s\n' '================================================================================'; \
        printf 'ca-certificates %s (Debian): /etc/ssl/certs/ca-certificates.crt\n' "$version"; \
        printf 'License: MPL-2.0 (certificate data)\n'; \
        printf 'Source: https://snapshot.debian.org/package/ca-certificates/%s/\n' "$version"; \
        printf 'MPL-2.0 Source Code Form: the Source address above.\n'; \
        printf '%s\n' '--------------------------------------------------------------------------------'; \
        printf 'copyright:\n\n'; \
        cat /usr/share/doc/ca-certificates/copyright; \
      } > "/work/licenses/$image"; \
    done; \
    cp /etc/ssl/certs/ca-certificates.crt /work/ca-certificates.crt; \
    cp /work/checkout/LICENSE /work/LICENSE; \
    mkdir -p \
      /work/dirs/ruralzd/etc/ssl/certs \
      /work/dirs/ruralzd/usr/local/bin \
      /work/dirs/ruralzd/usr/share/doc/ruralzd \
      /work/dirs/ruralzd/var/lib \
      /work/dirs/ruralz-control/etc/ssl/certs \
      /work/dirs/ruralz-control/usr/local/bin \
      /work/dirs/ruralz-control/usr/share/doc/ruralz-control \
      /work/dirs/ruralz-control/usr/share/doc/ruralz \
      /work/dirs/ruralz-control/usr/share/doc/ruralz-control-kube \
      /work/dirs/ruralz-control/var/lib; \
    chmod -R 0755 /work/dirs; \
    install -d -m 0700 /work/varlib/ruralz

# In each final stage the directories come first: a COPY --chmod gives a
# directory it creates its mode, so a 0644 file would leave its directories
# untraversable, and a COPY --chown gives one its owner.
FROM scratch AS ruralzd
ARG TARGETARCH
ARG VERSION=0.0.0-dev
ARG COMMIT=unknown
COPY --from=certs /work/dirs/ruralzd/ /
COPY --from=certs --chmod=0644 /work/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --chmod=0755 dist/linux_${TARGETARCH}/ruralzd /usr/local/bin/ruralzd
COPY --from=certs --chmod=0644 /work/LICENSE /usr/share/doc/ruralzd/LICENSE
COPY --chmod=0644 dist/notices/ruralzd_linux_${TARGETARCH}/NOTICE /usr/share/doc/ruralzd/NOTICE
COPY --from=certs --chmod=0644 /work/licenses/ruralzd /usr/share/doc/ruralzd/THIRD_PARTY_LICENSES
COPY --from=certs --chown=65532:65532 /work/varlib/ /var/lib/
LABEL org.opencontainers.image.title="ruralzd" \
      org.opencontainers.image.description="Ruralz Gateway" \
      org.opencontainers.image.source="https://github.com/ravindu-rev/ruralz" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="Revington" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}"
USER 65532:65532
EXPOSE 8080/tcp 8443/tcp 8443/udp 9901/tcp
ENTRYPOINT ["/usr/local/bin/ruralzd"]

# The REST API and Ruralz Console, the Control Stream, replication and join,
# the conversion webhook of the Kubernetes definitions, then the admin API.
FROM scratch AS ruralz-control
ARG TARGETARCH
ARG VERSION=0.0.0-dev
ARG COMMIT=unknown
COPY --from=certs /work/dirs/ruralz-control/ /
COPY --from=certs --chmod=0644 /work/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --chmod=0755 dist/linux_${TARGETARCH}/ruralz-control /usr/local/bin/ruralz-control
COPY --from=certs --chmod=0644 /work/LICENSE /usr/share/doc/ruralz-control/LICENSE
COPY --chmod=0644 dist/notices/ruralz-control_linux_${TARGETARCH}/NOTICE /usr/share/doc/ruralz-control/NOTICE
COPY --from=certs --chmod=0644 /work/licenses/ruralz-control /usr/share/doc/ruralz-control/THIRD_PARTY_LICENSES
COPY --chmod=0755 dist/linux_${TARGETARCH}/ruralz /usr/local/bin/ruralz
COPY --from=certs --chmod=0644 /work/LICENSE /usr/share/doc/ruralz/LICENSE
COPY --chmod=0644 dist/notices/ruralz_linux_${TARGETARCH}/NOTICE /usr/share/doc/ruralz/NOTICE
COPY --chmod=0644 dist/notices/ruralz_linux_${TARGETARCH}/THIRD_PARTY_LICENSES /usr/share/doc/ruralz/THIRD_PARTY_LICENSES
COPY --chmod=0755 dist/linux_${TARGETARCH}/ruralz-control-kube /usr/local/bin/ruralz-control-kube
COPY --from=certs --chmod=0644 /work/LICENSE /usr/share/doc/ruralz-control-kube/LICENSE
COPY --chmod=0644 dist/notices/ruralz-control-kube_linux_${TARGETARCH}/NOTICE /usr/share/doc/ruralz-control-kube/NOTICE
COPY --chmod=0644 dist/notices/ruralz-control-kube_linux_${TARGETARCH}/THIRD_PARTY_LICENSES /usr/share/doc/ruralz-control-kube/THIRD_PARTY_LICENSES
COPY --from=certs --chown=65532:65532 /work/varlib/ /var/lib/
LABEL org.opencontainers.image.title="ruralz-control" \
      org.opencontainers.image.description="Ruralz Control" \
      org.opencontainers.image.source="https://github.com/ravindu-rev/ruralz" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="Revington" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}"
USER 65532:65532
EXPOSE 8090/tcp 8091/tcp 8092/tcp 8093/tcp 9902/tcp
ENTRYPOINT ["/usr/local/bin/ruralz-control"]
