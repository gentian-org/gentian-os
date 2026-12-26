# The tools every Job that moves a tenant's objects runs with: rclone, for the
# object store (plain S3, whichever server the cluster runs), and age, tar and
# coreutils, for the bundle each artefact becomes. curl and jq, for the Jobs
# that provision, export and import a tenant's identity realm through the
# identity provider's administration API. Built in CI beside the operator and
# tagged as it is, so a Job runs the tools of the operator that made it.
# Nothing is fetched or installed when a Job runs, and every Job runs it as
# the user below.
#
# util-linux-misc for script(1): age reads a passphrase only from a terminal,
# and script gives it one (internal/backup/encrypt.go).
FROM ghcr.io/rclone/rclone:1.76.1@sha256:62dae32d3bf7a5d665b6bdb184ae8a154f94a4ef3481de0172d9f25768166134 AS rclone

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache age coreutils tar gzip ca-certificates util-linux-misc curl jq
COPY --from=rclone /usr/local/bin/rclone /usr/local/bin/rclone
# No home directory to write a config to: every Job configures rclone
# through its environment (RCLONE_CONFIG_<REMOTE>_*).
ENV RCLONE_CONFIG=/dev/null
USER 65532
