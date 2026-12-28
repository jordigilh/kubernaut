# Rebuilds the memory-eater E2E fixture image.
#
# The original image (us-central1-docker.pkg.dev/genuine-flight-317411/devel/
# memory-eater:1.0) was deleted from its registry with no source surviving,
# which took down every E2E lane that gates on a real OOMKill. This
# Dockerfile + main.go reproduce the image's documented contract; the push
# target is the repo-owned CI/test registry (quay.io/kubernaut-cicd, the
# same namespace as the test-workflows and tekton-bundles fixtures).
#
# The busybox base is a CONTRACT, not convenience: the fullpipeline
# history-2496 journey execs a readiness probe
# (`sh -c 'cat /sys/fs/cgroup/memory.max ...'`) inside the memory-eater
# container, so the image must carry a POSIX shell, cat, and test.
#
# Build and push (multi-arch, via this directory's build-and-push.sh,
# mirroring test/fixtures/job/build-and-push.sh):
#   ./build-and-push.sh              # multi-arch + push
#   ./build-and-push.sh --local      # current arch only, no push

FROM golang:1.26-alpine AS build
COPY main.go /src/main.go
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/memory-eater /src/main.go

FROM busybox:1.36
COPY --from=build /out/memory-eater /memory-eater
ENTRYPOINT ["/memory-eater"]
