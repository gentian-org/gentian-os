# Builds the provider jar and ships it in an image whose only job is to be
# copied from: Keycloak's pod runs it as an init container that places the jar
# in /opt/keycloak/providers. Keycloak's own image stays upstream's, unmodified.
# On the build platform: a jar is the same bytes for every architecture, and
# under emulation Maven took four times as long to produce it.
FROM --platform=$BUILDPLATFORM maven:3.10.0-eclipse-temurin-27@sha256:a83dca2f65c72ace081f55a63231adbd6d88741caa4fdc68f7d5c9e450d1070c AS build
WORKDIR /src
COPY pom.xml .
RUN mvn -q -B dependency:go-offline
COPY src/ src/
RUN mvn -q -B package

FROM busybox:1.38@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4
COPY --from=build /src/target/gentian-keycloak-event-listener.jar /providers/gentian-keycloak-event-listener.jar
USER 65532:65532
ENTRYPOINT ["cp", "/providers/gentian-keycloak-event-listener.jar", "/target/"]
