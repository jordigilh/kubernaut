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

package main

import (
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kaaudit "github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	kaconfig "github.com/jordigilh/kubernaut/internal/kubernautagent/config"
)

// IT-KA-2769-002 (#2769, BR-KA-267/#1949, FedRAMP AU-9): the production audit
// store construction must wrap the buffered DS store in the bounded store so
// every best-effort audit emission on a request goroutine (GVK gate events,
// tool-call audits, session events) is deadline-bounded. Without this wiring
// the bound exists as a type but nothing in cmd/ constructs it, and a wedged
// DS/token-transport write still parks the per-RR interactive session mutex.
var _ = Describe("cmd/kubernautagent buildAuditStore — bounded write wiring (#2769)", func() {
	It("IT-KA-2769-002: returns the buffered store wrapped by the bounded store at the default bound", func() {
		cfg := &kaconfig.Config{}
		cfg.Runtime.Audit.Enabled = true
		cfg.Integrations.DataStorage.URL = "https://datastorage.invalid"

		store, cleanup := buildAuditStore(cfg, nil, logr.Discard())
		defer cleanup()

		Expect(store).NotTo(BeNil())
		bounded, ok := store.(*kaaudit.BoundedDSAuditStore)
		Expect(ok).To(BeTrue(),
			"production audit store must be the bounded wrapper — an unwrapped store reintroduces the #2769 wedge")
		Expect(bounded.WriteBound()).To(Equal(kaaudit.DefaultAuditWriteBound))
		Expect(bounded.WriteBound()).To(BeNumerically("<", 30*time.Second),
			"the write bound must sit below the GVK gate's toolCallTimeout and the interactive inactivity bound")
	})
})
