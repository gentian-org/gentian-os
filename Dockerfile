# Build stage
# BUILDPLATFORM keeps the compile on the native runner while GOARCH targets the
# requested platform — a cross-compile, not emulation, which for a static Go
# binary is both correct and far faster than running the toolchain under QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder
ARG TARGETARCH

WORKDIR /workspace

# Cache module downloads
COPY go.mod go.sum ./
# The API is a module of its own that this one replaces with ./api, so its
# go.mod has to be here before anything can be resolved.
COPY api/go.mod api/go.sum api/
RUN go mod download

# Copy source
COPY api/ api/
COPY internal/ internal/
COPY cmd/ cmd/

# Build the manager binary
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -o manager ./cmd

# The director ships in the same image and runs as its own Deployment with its
# own identity: one image to build, scan and pin, two processes that share no
# credential. Which binary runs is the Deployment's command.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o director ./cmd/director

# The ext-auth bouncer ships the same way: the edge's one enforcement point, run
# in the edge namespace from this image with its own command.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o bouncer ./cmd/bouncer

# The usher beside it: the reads a signed-in person's desktop asks for, from a
# process that holds nothing but the two things the bouncer holds.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o usher ./cmd/usher

# The dispatcher: what starts a run for a component that asks, as one pod in
# the tenant's namespace for runs. And the run program, the first process of
# such a pod, which an init container of this image copies into it.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o dispatcher ./cmd/dispatcher
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o run-program ./cmd/run

# The custodian: what sets a credential in the vault for the person entitled
# to. Its own process and ServiceAccount, so the identity that can write a
# secret is not shared with anything that can read one.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o custodian ./cmd/custodian
# The confidant: what keeps secrets of a person for the components that act
# for them (cmd/confidant).
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o confidant ./cmd/confidant

# The registrar: what keeps the list of people at Keycloak. Its own process
# and ServiceAccount, so the credential that manages who may sign in is not
# held by the process that pushes to git.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o registrar ./cmd/registrar

# The arbiter: the one way into the app instance of OpenFGA, run in the
# system namespace beside it with its own ServiceAccount. The only holder of
# that instance's key.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o arbiter ./cmd/arbiter

# vault-migrator: what a release changes in the vault, run once per release.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o vault-migrator ./cmd/vault-migrator

# homesync: keeps the calendars and contacts the tenant's apps keep of their
# own equal to the tenant's home. One per tenant, placed in its namespace.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o homesync ./cmd/homesync

# porter: the platform's file dialog. One per tenant, placed in its namespace.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o porter ./cmd/porter

# liaison: keeps a person's sign-ins at services outside the cluster. One in
# a tenant that has an app which comes with it.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o liaison ./cmd/liaison
# What a deployments repository asks of this image before it is installed
# with it: the files and fields its schema no longer takes.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o schema-check ./cmd/schema-check
# gitserver: the deployments repository of a cluster that keeps it inside
# itself (--lite). git's own http-backend behind one login; the runtime
# stage below already has git.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -o gitserver ./cmd/gitserver

# ── Runtime stage ──────────────────────────────────────────────────────────────
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# gnupg: the director signs what it commits (AD-2), and git shells out to
# gpg to do it. Without it every commit is unsigned and Argo CD refuses the
# repository -- which would show up as a cluster that syncs nothing, several
# layers from the missing package.
RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates gnupg \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /workspace/manager /manager
COPY --from=builder /workspace/director /director
COPY --from=builder /workspace/bouncer /bouncer
COPY --from=builder /workspace/usher /usher
COPY --from=builder /workspace/dispatcher /dispatcher
COPY --from=builder /workspace/run-program /run-program
COPY --from=builder /workspace/custodian /custodian
COPY --from=builder /workspace/confidant /confidant
COPY --from=builder /workspace/registrar /registrar
COPY --from=builder /workspace/homesync /homesync
COPY --from=builder /workspace/porter /porter
COPY --from=builder /workspace/liaison /liaison
COPY --from=builder /workspace/schema-check /schema-check
COPY --from=builder /workspace/gitserver /gitserver
COPY --from=builder /workspace/arbiter /arbiter
COPY --from=builder /workspace/vault-migrator /vault-migrator

USER 65532:65532

ENTRYPOINT ["/manager"]
