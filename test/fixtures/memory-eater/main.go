// Command memory-eater is the E2E/demo fixture workload that triggers real
// OOMKill events. It replaces the deleted
// us-central1-docker.pkg.dev/genuine-flight-317411/devel/memory-eater:1.0
// image; this source reproduces that image's documented contract exactly:
//
//	args: initial_memory initial_duration target_memory target_duration hold_duration
//
// It allocates initial_memory over initial_duration seconds, grows to
// target_memory over target_duration seconds, then holds the allocation for
// hold_duration seconds and exits 0. With a container memory limit below
// target_memory the kernel OOM-kills PID 1 (exit 137, real OOMKill event);
// with a limit above target the pod stays Running through the hold window
// (the fixed-pod contract the oomkill-increase-memory remediation relies
// on, per DeployMemoryEaterNamed's args comment).
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// held keeps every allocated buffer reachable so the runtime cannot reclaim
// it; the allocation must show up as resident memory for the OOMKill to be
// real, not virtual.
var held [][]byte

// parseMem parses a Kubernetes-style memory quantity (Mi/Ki/Gi suffix or
// bare bytes).
func parseMem(s string) (int, error) {
	s = strings.TrimSpace(s)
	for _, suffix := range []struct {
		s string
		m int
	}{
		{"Gi", 1 << 30},
		{"Mi", 1 << 20},
		{"Ki", 1 << 10},
	} {
		if strings.HasSuffix(s, suffix.s) {
			v, err := strconv.Atoi(strings.TrimSuffix(s, suffix.s))
			if err != nil {
				return 0, err
			}
			return v * suffix.m, nil
		}
	}
	return strconv.Atoi(s)
}

// parseDur parses a whole number of seconds.
func parseDur(s string) (time.Duration, error) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return time.Duration(v) * time.Second, nil
}

// alloc touches n bytes one page at a time so the pages become resident
// (RSS), not just virtually mapped.
func alloc(n int) {
	const pageSize = 4096
	buf := make([]byte, n)
	for i := 0; i < n; i += pageSize {
		buf[i] = 1
	}
	held = append(held, buf)
}

// ramp allocates `to - from` bytes spread evenly over d, so memory growth
// is observable as a ramp (matching the original image's growth-phase
// behavior the OOMKill timing depends on).
func ramp(from, to int, d time.Duration) {
	if to <= from || d <= 0 {
		alloc(to - from)
		return
	}
	steps := int(d / (10 * time.Millisecond))
	if steps < 1 {
		steps = 1
	}
	chunk := (to - from) / steps
	interval := d / time.Duration(steps)
	for i := 0; i < steps; i++ {
		if i == steps-1 {
			chunk = to - from - chunk*(steps-1)
		}
		alloc(chunk)
		time.Sleep(interval)
	}
}

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintf(os.Stderr, "usage: %s initial_memory initial_duration target_memory target_duration hold_duration\n", os.Args[0])
		os.Exit(1)
	}
	initial, err := parseMem(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "initial_memory: %v\n", err)
		os.Exit(1)
	}
	initialDur, err := parseDur(os.Args[2])
	if err != nil {
		fmt.Fprintf(os.Stderr, "initial_duration: %v\n", err)
		os.Exit(1)
	}
	target, err := parseMem(os.Args[3])
	if err != nil {
		fmt.Fprintf(os.Stderr, "target_memory: %v\n", err)
		os.Exit(1)
	}
	targetDur, err := parseDur(os.Args[4])
	if err != nil {
		fmt.Fprintf(os.Stderr, "target_duration: %v\n", err)
		os.Exit(1)
	}
	hold, err := parseDur(os.Args[5])
	if err != nil {
		fmt.Fprintf(os.Stderr, "hold_duration: %v\n", err)
		os.Exit(1)
	}

	ramp(0, initial, initialDur)
	ramp(initial, target, targetDur)
	time.Sleep(hold)
}
