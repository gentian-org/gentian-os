# What Postfix asks before it takes a message from a client that signed in
# (main.go): one static binary and nothing else. The tests run in the build,
# so an image whose tests fail is never made.
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS builder
ARG TARGETARCH
WORKDIR /src
COPY go.mod main.go main_test.go ./
RUN go vet ./... && go test ./...
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /mail-policy .

FROM scratch
COPY --from=builder /mail-policy /mail-policy
USER 65532:65532
ENTRYPOINT ["/mail-policy"]
