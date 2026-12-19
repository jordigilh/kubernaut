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
	"bytes"

	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = It("IT-FMC-2820-001 [BR-LOG-001] writes schema records from the host logger", func() {
	var out bytes.Buffer
	newHostLogger(&out).WithName("cache").Info("host ready")
	lines := logschema.Lines(out.String())
	Expect(logschema.FindByMessage(lines, "host ready")).To(HaveLen(1), out.String())
	for _, line := range lines {
		Expect(logschema.CheckLine(line, "fleetmetadatacache")).To(Succeed())
	}
})
