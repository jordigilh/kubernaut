# Kubernaut Must-Gather Diagnostic Collection Tool
# BR-PLATFORM-001: Enterprise diagnostic collection following OpenShift must-gather pattern
# Base: UBI10 Standard (includes tar, gzip, findutils, coreutils pre-installed)
# Tools: kubectl, jq for Kubernetes diagnostics
#
# DD-PLATFORM-013 / Issue #2878: the sanitizer is mg-redact, a static Go
# binary built in the builder stage below from
# pkg/shared/sanitization/mustgather (the one pattern owner shared with
# the service-side sanitizers). The build context is the REPO ROOT (see
# Makefile / ci-pipeline.yml / release.yml / must-gather-tests.yml) so
# COPY can reach pkg/shared/sanitization and go.mod.
#
# In-image build rationale (owner decision, DD-PLATFORM-013): the binary
# is compiled with the CURRENT Go toolchain, keeping the trivy scan clean
# -- unlike the frozen go1.24.11 gitleaks binary that needed 42 CVE
# exceptions in .trivyignore. The builder image is pinned by digest;
# cross-compilation mirrors the gitleaks pattern (GOARCH=$TARGETARCH).

# ========================================
# Stage 1: build the mg-redact sanitizer binary
# ========================================
FROM docker.io/library/golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS redactor-builder

# TARGETARCH is passed by CI (--build-arg TARGETARCH=amd64/arm64). When
# unset (local podman build flows), the builder stage itself already runs
# under the requested platform, so `go env GOARCH` is correct.
ARG TARGETARCH

WORKDIR /src

# Module graph first (layer-cache-friendly); the redactor's only external
# dependency is gopkg.in/yaml.v3.
COPY go.mod go.sum ./
COPY cmd/must-gather/redactor/ ./cmd/must-gather/redactor/
COPY pkg/shared/sanitization/ ./pkg/shared/sanitization/

RUN CGO_ENABLED=0 GOOS=linux \
    GOARCH=$([ -n "${TARGETARCH}" ] && echo "${TARGETARCH}" || go env GOARCH) \
    go build -trimpath -ldflags="-s -w" -o /out/mg-redact ./cmd/must-gather/redactor

# ========================================
# Stage 2: runtime image
# ========================================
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

# Install jq (JSON). Python 3 + PyYAML left the image with the #2878
# redactor replacement: mg-redact (built above) handles the structural
# redaction of both JSON and YAML, so the python3-pyyaml dnf step and
# the redact_struct.py script are gone. The direct-download fallback for
# jq is kept (CodeRabbit r4989011455 lesson: a jq resolution failure
# must not abort an unrelated install transaction).
ARG TARGETARCH
RUN (dnf install -y jq || \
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

# Copy the sanitizer binary from the builder stage (DD-PLATFORM-013)
COPY --from=redactor-builder /out/mg-redact /usr/local/bin/mg-redact

# Verify tools are available (skip kubectl version check due to runtime issues in build context)
RUN jq --version && \
    gitleaks version && \
    echo "token: probe" | /usr/local/bin/mg-redact text | grep -F '[REDACTED]' && \
    tar --version && \
    gzip --version && \
    test -x /usr/local/bin/kubectl

# Copy must-gather collection scripts (paths are relative to the repo-root
# build context)
COPY cmd/must-gather/gather.sh /usr/bin/gather
COPY cmd/must-gather/collectors/ /usr/share/must-gather/collectors/
COPY cmd/must-gather/sanitizers/ /usr/share/must-gather/sanitizers/
COPY cmd/must-gather/utils/ /usr/share/must-gather/utils/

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
