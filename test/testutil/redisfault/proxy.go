/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package redisfault controls only the external Redis wire for lost-reply tests.
package redisfault

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alicebob/miniredis/v2/proto"
)

// Proxy forwards RESP requests to a real or controlled Redis server. It can
// discard one successful EVALSHA response *after* receiving the entire reply,
// proving execution before disconnect, while continuing to accept reconnects,
// and it can hold one successful reply's delivery (#2858), pausing the
// client at the wire boundary until released.
type Proxy struct {
	listener net.Listener
	backend  string
	mu       sync.Mutex
	armed    string
	calls    map[string]int
	holdVerb string
	holdNth  int
	holdSeen int
	holdCap  chan struct{}
	holdRel  chan struct{}
	closedCh chan struct{}
	conns    map[net.Conn]struct{}
	closed   bool
	wg       sync.WaitGroup
}

func New(ctx context.Context, backend string) (*Proxy, error) {
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for redis fault proxy: %w", err)
	}
	p := &Proxy{listener: listener, backend: backend, calls: make(map[string]int), conns: make(map[net.Conn]struct{}), closedCh: make(chan struct{})}
	p.wg.Add(1)
	go p.accept(ctx)
	return p, nil
}

func (p *Proxy) Addr() string { return p.listener.Addr().String() }

func (p *Proxy) Arm(verb string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = verb
}

// HoldReply arms a one-shot reply hold: the next successful reply for the
// verb is received from the backend but its delivery to the client is
// paused until the returned release function runs. The captured channel is
// closed once the reply is in hand, so a test can synchronize work in the
// window between server-side execution and client-side visibility (#2858:
// a real registration transition between a fenced read and its guard).
// While the hold is active the paused connection is head-of-line blocked;
// pooled clients continue on other connections. Call release exactly once —
// it is idempotent, and Close unblocks a still-held reply.
func (p *Proxy) HoldReply(verb string) (release func(), captured <-chan struct{}) {
	return p.HoldReplyNth(verb, 1)
}

// HoldReplyNth holds the nth successful reply for the verb (1-based), letting
// a test pause a LATER read — e.g. the namespace inheritance read that
// follows a completed resource read (#2858 review, discussion 4956623790).
func (p *Proxy) HoldReplyNth(verb string, nth int) (release func(), captured <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.holdCap != nil {
		// Defensive: a previous arm never captured; unblock its waiter.
		close(p.holdCap)
	}
	capturedCh := make(chan struct{})
	p.holdVerb = verb
	p.holdNth = nth
	p.holdSeen = 0
	p.holdCap = capturedCh
	release = func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.holdRel != nil {
			close(p.holdRel)
			p.holdRel = nil
		}
	}
	return release, capturedCh
}

func (p *Proxy) Calls(verb string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[verb]
}

func (p *Proxy) Close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.closedCh)
	}
	_ = p.listener.Close()
	for conn := range p.conns {
		_ = conn.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *Proxy) accept(ctx context.Context) {
	defer p.wg.Done()
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = conn.Close()
			return
		}
		p.conns[conn] = struct{}{}
		p.wg.Add(1)
		p.mu.Unlock()
		go p.forward(ctx, conn)
	}
}

func (p *Proxy) forward(ctx context.Context, client net.Conn) {
	defer p.wg.Done()
	defer func() {
		_ = client.Close()
		p.mu.Lock()
		delete(p.conns, client)
		p.mu.Unlock()
	}()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	backend, err := dialer.DialContext(ctx, "tcp", p.backend)
	if err != nil {
		return
	}
	defer func() { _ = backend.Close() }()
	requests, replies := bufio.NewReader(client), bufio.NewReader(backend)
	for {
		request, err := proto.Read(requests)
		if err != nil {
			return
		}
		verb := scriptVerb(request)
		p.mu.Lock()
		p.calls[verb]++
		p.mu.Unlock()
		if err := backend.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		if _, err := io.WriteString(backend, request); err != nil {
			return
		}
		reply, err := proto.Read(replies)
		if err != nil {
			return
		}
		if !p.deliver(ctx, client, verb, reply) {
			return
		}
	}
}

// deliver applies the armed drop and hold policies to a received reply and
// writes it to the client. It returns false when the connection must be
// closed (armed drop, context done, closed proxy, or write failure).
func (p *Proxy) deliver(ctx context.Context, client net.Conn, verb, reply string) bool {
	drop, holdRelease := p.applyPolicies(verb, reply)
	if drop {
		return false
	}
	if holdRelease != nil {
		select {
		case <-holdRelease:
		case <-ctx.Done():
			return false
		case <-p.closedCh:
			return false
		}
	}
	if _, err := io.WriteString(client, reply); err != nil {
		return false
	}
	return true
}

// applyPolicies consumes the armed drop and hold policies for a received
// reply: drop reports an armed one-shot drop, and holdRelease is non-nil when
// this reply's delivery must pause until released.
func (p *Proxy) applyPolicies(verb, reply string) (drop bool, holdRelease chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if verb != "" && p.armed == verb && !strings.HasPrefix(reply, "-") {
		p.armed = ""
		return true, nil
	}
	if verb == "" || p.holdVerb != verb || strings.HasPrefix(reply, "-") {
		return false, nil
	}
	p.holdSeen++
	if p.holdSeen != p.holdNth {
		return false, nil
	}
	holdRelease = make(chan struct{})
	p.holdRel = holdRelease
	p.holdVerb = ""
	if p.holdCap != nil {
		close(p.holdCap)
		p.holdCap = nil
	}
	return false, holdRelease
}

func scriptVerb(request string) string {
	args, err := proto.ReadStrings(request)
	if err != nil {
		return ""
	}
	// SCRIPT LOAD is a 3-element RESP array ("script", "load", body): the
	// bulk-string body can contain anything, so match on the command words
	// alone (#2870: holds on a SCRIPT LOAD reply prove admission
	// deadline-awareness while a loader is stalled at the wire). Exact-shape
	// match: a future variant (extra args, pipelining) would silently fall
	// out of this classification — holds would stop capturing, which the
	// UT-FMC-2870-007 fidelity spec would catch.
	if len(args) == 3 && strings.EqualFold(args[0], "script") && strings.EqualFold(args[1], "load") {
		return "script:load"
	}
	if len(args) < 4 || !strings.EqualFold(args[0], "evalsha") {
		return ""
	}
	keys, err := strconv.Atoi(args[2])
	if err != nil || keys < 0 || 3+keys >= len(args) {
		return ""
	}
	return args[3+keys]
}
