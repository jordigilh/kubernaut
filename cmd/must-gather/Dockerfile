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
# -- unlike the frozen go1.24.11 gitleaks binary that used to run this
# gate and needed 42 CVE exceptions in .trivyignore. The builder image is
# pinned by digest; cross-compilation mirrors the gitleaks pattern
# (GOARCH=$TARGETARCH).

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
FROM registry.access.redhat.com/ubi10/ubi:latest@sha256:7494c76b006644073236523ae5c1f5fb45755746848438ea614460fab0094767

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

# Install betterleaks for the post-sanitization verification gate
# (Issue #2839 / #2878 / #2891 gitleaks -> betterleaks swap): an
# upstream-maintained secret scanner fail-closes the bundle when the
# masking heuristics miss a credential. Pinned exact version, sha256
# digests embedded below (verified against the release checksums.txt on
# 2026-12-20), single static binary, MIT (tarball LICENSE verified).
# NOTE: betterleaks, like gitleaks before it, names its amd64 asset
# "x64" (unlike kubectl/jq). NEVER add -v/--validate/--analyze to any
# in-image invocation: those make network calls.
ARG TARGETARCH
ENV BETTERLEAKS_VERSION=2.0.3
RUN if [ "${TARGETARCH}" = "arm64" ]; then BL_ARCH="arm64"; else BL_ARCH="x64"; fi && \
    curl -sSfL -o /tmp/betterleaks.tar.gz \
        "https://github.com/betterleaks/betterleaks/releases/download/v${BETTERLEAKS_VERSION}/betterleaks_${BETTERLEAKS_VERSION}_linux_${BL_ARCH}.tar.gz" && \
    case "${BL_ARCH}" in \
        x64) echo "08300905d9c526a19712779ba05084a734ed9fdcc633da72a8ec4a708a6ba2ac  /tmp/betterleaks.tar.gz" ;; \
        arm64) echo "8790663ed57553f56aa8b750773c745fc900a5bf88055a224317fea37f096927  /tmp/betterleaks.tar.gz" ;; \
    esac | sha256sum -c - && \
    tar -xzf /tmp/betterleaks.tar.gz -C /usr/local/bin betterleaks && \
    chmod +x /usr/local/bin/betterleaks && \
    rm -f /tmp/betterleaks.tar.gz

# Copy the sanitizer binary from the builder stage (DD-PLATFORM-013)
COPY --from=redactor-builder /out/mg-redact /usr/local/bin/mg-redact

# Verify tools are available (skip kubectl version check due to runtime issues in build context)
RUN jq --version && \
    betterleaks version && \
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

# Make scripts executable, and verify the shipped scanner config parses
# under the pinned binary (Issue #2891): a config the pinned betterleaks
# rejects would otherwise only surface at gate time inside a live run.
RUN chmod +x /usr/bin/gather && \
    chmod +x /usr/share/must-gather/collectors/*.sh && \
    chmod +x /usr/share/must-gather/sanitizers/*.sh && \
    chmod +x /usr/share/must-gather/utils/*.sh && \
    betterleaks config check /usr/share/must-gather/sanitizers/betterleaks.toml

# Create output directory
RUN mkdir -p /must-gather

# Set working directory
WORKDIR /must-gather

# Default command
ENTRYPOINT ["/usr/bin/gather"]
