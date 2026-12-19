# Kubernaut Must-Gather Diagnostic Collection Tool
# BR-PLATFORM-001: Enterprise diagnostic collection following OpenShift must-gather pattern
# Base: UBI10 Standard (includes tar, gzip, findutils, coreutils pre-installed)
# Tools: kubectl, jq for Kubernetes diagnostics

FROM registry.access.redhat.com/ubi10/ubi:latest@sha256:dd6d48c8ee2c9f29f76f8b00edbd936a8993980a0804140a9cb5a1a90533b992

ARG APP_VERSION=dev
ARG GIT_COMMIT=unknown
ARG BUILD_DATE=unknown

# OCI standard labels
LABEL org.opencontainers.image.source="https://github.com/jordigilh/kubernaut" \
      org.opencontainers.image.version="${APP_VERSION}" \
      org.opencontainers.image.revision="${GIT_COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.title="kubernaut-must-gather"

LABEL maintainer="Kubernaut Platform Team" \
      description="Kubernaut must-gather diagnostic collection tool" \
      io.k8s.description="Collects diagnostic data from Kubernaut platform for support and troubleshooting" \
      io.k8s.display-name="Kubernaut Must-Gather" \
      io.openshift.tags="kubernaut,diagnostics,must-gather" \
      version="1.0.0"

# UBI Standard already includes: tar, gzip, findutils, util-linux, coreutils
# Only install additional tools we need

# Install kubectl (client v1.38.0 - 2026-12-16 CVE remediation: bumped from v1.36.2
# to pick up Go 1.27.5, golang.org/x/net v0.63.0 and golang.org/x/text v0.44.0,
# which fix all previously accepted kubectl CVEs except the two residual x/net
# findings covered by cmd/must-gather/.trivyignore -- see DD-PLATFORM-003 and
# Issue #1662. v1.38 is outside kubectl's official +/-1 minor version-skew window
# for the documented server versions 1.30-1.32; the read-only collector command
# surface was validated empirically for the v1.36 bump -- the v1.38 re-validation
# spike is tracked as a follow-up in Issue #1662.)
# Use TARGETARCH to download correct architecture binary
ARG TARGETARCH
RUN curl -LO "https://dl.k8s.io/release/v1.38.0/bin/linux/${TARGETARCH}/kubectl" && \
    chmod +x kubectl && \
    mv kubectl /usr/local/bin/kubectl

# Install jq (JSON) and python3-pyyaml (YAML) for structural redaction.
# CodeRabbit r4989011455: PyYAML is installed as its own REQUIRED dnf
# step -- combining it with jq let a jq resolution failure abort the
# whole transaction (leaving PyYAML uninstalled, failing the build at
# `import yaml` later); the direct-download fallback applies to jq only.
ARG TARGETARCH
RUN dnf install -y python3-pyyaml && \
    (dnf install -y jq || \
     (if [ "${TARGETARCH}" = "arm64" ]; then JQ_ARCH="arm64"; else JQ_ARCH="amd64"; fi && \
      curl -L "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-${JQ_ARCH}" -o /usr/local/bin/jq && \
      chmod +x /usr/local/bin/jq)) && \
    dnf clean all

# Install gitleaks for the post-sanitization verification gate
# (Issue #2839 / #2878 gitleaks-as-gate): an upstream-maintained secret
# scanner fail-closes the bundle when the masking heuristics miss a
# credential. Pinned version; single static binary. NOTE: gitleaks
# names its amd64 asset "x64" (unlike kubectl/jq).
ARG TARGETARCH
ENV GITLEAKS_VERSION=8.30.1
RUN if [ "${TARGETARCH}" = "arm64" ]; then GL_ARCH="arm64"; else GL_ARCH="x64"; fi && \
    curl -L "https://github.com/gitleaks/gitleaks/releases/download/v${GITLEAKS_VERSION}/gitleaks_${GITLEAKS_VERSION}_linux_${GL_ARCH}.tar.gz" \
    | tar -xz -C /usr/local/bin gitleaks && \
    chmod +x /usr/local/bin/gitleaks

# Verify tools are available (skip kubectl version check due to runtime issues in build context)
RUN jq --version && \
    python3 -c "import yaml; print('pyyaml', yaml.__version__)" && \
    gitleaks version && \
    tar --version && \
    gzip --version && \
    test -x /usr/local/bin/kubectl

# Copy must-gather collection scripts
COPY gather.sh /usr/bin/gather
COPY collectors/ /usr/share/must-gather/collectors/
COPY sanitizers/ /usr/share/must-gather/sanitizers/
COPY utils/ /usr/share/must-gather/utils/

# Make scripts executable
RUN chmod +x /usr/bin/gather && \
    chmod +x /usr/share/must-gather/collectors/*.sh && \
    chmod +x /usr/share/must-gather/sanitizers/*.sh && \
    chmod +x /usr/share/must-gather/utils/*.sh

# Create output directory
RUN mkdir -p /must-gather

# Set working directory
WORKDIR /must-gather

# Default command
ENTRYPOINT ["/usr/bin/gather"]

