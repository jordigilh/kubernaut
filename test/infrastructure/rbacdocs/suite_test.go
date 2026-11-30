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

// Package rbacdocs owns the user-facing roles-and-capabilities reference
// (docs/user/ROLES_AND_CAPABILITIES.md): the production tool-registry
// scanner, the renderer, and the parity specs. It is a concern-scoped
// package so the whole concern runs as one unit -- `go test
// ./test/infrastructure/rbacdocs` -- with no Ginkgo focus incantations,
// unlike the mixed test/infrastructure suite.
package rbacdocs

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestRBACDocs(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "RBAC Docs Suite (BR-RBAC-012/014)")
}
