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

package ka_test

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
)

// #2370 CodeRabbit F1/F7: the ownership-guarded pool release and the typed
// tool-error parsing the browser-safe cancel route depends on.
var _ = Describe("#2370 pool ownership and typed tool errors", func() {
	Describe("UT-AF-2370-016: ReleaseIfOwner releases only the session the caller used", func() {
		newPoolWithSessions := func() (*ka.KASessionPool, ka.PoolSession, ka.PoolSession) {
			var created []ka.PoolSession
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					s := &mockPoolSession{
						callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
							resp := map[string]any{"status": "active"}
							b, _ := json.Marshal(resp)
							return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil
						},
					}
					created = append(created, s)
					return s, nil
				},
				MaxEntries: 10,
				Logger:     logr.Discard(),
			})
			ctx := ctxWithIdentity("alice", []string{"sre"})
			_, err := pool.Acquire(ctx, "ns/rr-replace", "alice")
			Expect(err).NotTo(HaveOccurred())
			// Simulate a concurrent stale eviction: release the entry and
			// let a new call park a replacement session in the pool.
			pool.Release("ns/rr-replace", "alice")
			_, err = pool.Acquire(ctx, "ns/rr-replace", "alice")
			Expect(err).NotTo(HaveOccurred())
			Expect(created).To(HaveLen(2))
			return pool, created[0], created[1]
		}

		It("is a no-op when the entry now holds a replacement session", func() {
			pool, original, replacement := newPoolWithSessions()

			released := pool.ReleaseIfOwner("ns/rr-replace", "alice", original)

			Expect(released).To(BeFalse(),
				"a delayed cancel must not release a replacement session parked by a concurrent call")
			Expect(pool.Size()).To(Equal(1), "the replacement entry stays pooled")
			Expect(replacement).NotTo(BeNil())
		})

		It("releases when the entry still holds the caller's session", func() {
			pool, _, replacement := newPoolWithSessions()

			released := pool.ReleaseIfOwner("ns/rr-replace", "alice", replacement)

			Expect(released).To(BeTrue())
			Expect(pool.Size()).To(Equal(0))
		})

		It("is a safe no-op for an already-released key", func() {
			pool, original, _ := newPoolWithSessions()
			pool.Release("ns/rr-replace", "alice")

			Expect(pool.ReleaseIfOwner("ns/rr-replace", "alice", original)).To(BeFalse())
			Expect(pool.Size()).To(Equal(0))
		})
	})

	Describe("UT-AF-2370-017: ParseToolErrorText parses KA's wire format", func() {
		// parseCode keeps error-typed values out of Expect (ginkgolinter):
		// "" means "did not parse".
		parseCode := func(text string) string {
			if te := ka.ParseToolErrorText(text); te != nil {
				return te.Code
			}
			return ""
		}
		parseMessage := func(text string) string {
			if te := ka.ParseToolErrorText(text); te != nil {
				return te.Message
			}
			return ""
		}

		It("parses code and message", func() {
			text := "not_found: No active investigation found for this remediation"
			Expect(parseCode(text)).To(Equal("not_found"))
			Expect(parseMessage(text)).To(Equal("No active investigation found for this remediation"))
			Expect(ka.NewToolError("not_found", "No active investigation found for this remediation").Error()).
				To(Equal("kubernaut agent: not_found: No active investigation found for this remediation"),
					"the typed error must reproduce the exact wire text for text-based consumers")
		})

		It("parses codes with a details suffix", func() {
			text := "session_active: Investigation is being driven by another user (map[driver:bob])"
			Expect(parseCode(text)).To(Equal("session_active"))
			Expect(parseMessage(text)).To(ContainSubstring("(map[driver:bob])"))
		})

		It("returns no parse for transport-shaped texts", func() {
			Expect(parseCode("connection refused by bearer-token transport")).To(BeEmpty())
			Expect(parseCode("")).To(BeEmpty())
			Expect(parseCode("403 Forbidden")).To(BeEmpty())
			// The wrapped client error must not parse: "kubernaut agent"
			// contains a space before the colon, failing the [a-z_]+ code.
			Expect(parseCode(fmt.Sprintf("kubernaut agent: %s", "internal transport noise"))).To(BeEmpty())
		})

		It("AsToolError unwraps through wrapped errors", func() {
			wrapped := fmt.Errorf("cancel: %w", ka.NewToolError("not_found", "no session"))
			te, ok := ka.AsToolError(wrapped)
			Expect(ok).To(BeTrue())
			Expect(te.Code).To(Equal("not_found"))
		})
	})
})
