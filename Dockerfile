# Used by goreleaser (dockers_v2): the binary is already cross-compiled and
# placed in the build context under $TARGETPLATFORM/.
#
# The binary is static, embeds the HomeWizard CA and time zone data, and needs
# no system CA bundle (VictoriaMetrics is plain HTTP on localhost), so the
# image is just the binary.
FROM scratch

ARG TARGETPLATFORM
COPY $TARGETPLATFORM/p1logger /p1logger

USER 65534:65534
ENTRYPOINT ["/p1logger"]
