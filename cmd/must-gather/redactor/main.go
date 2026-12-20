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

// mg-redact is the must-gather bundle redactor (BR-PLATFORM-001.9,
// DD-PLATFORM-013, Issue #2878). It replaces the redact_struct.py +
// sanitize-all.sh sed/ERE redaction chain with a single static binary
// built in-image from pkg/shared/sanitization/mustgather -- the one
// pattern owner shared with the service-side sanitizers.
//
// Usage: mg-redact [--identity] [--out FILE] {json|yaml|text}
//
// Reads the document from stdin and writes the (possibly unchanged)
// document to stdout, or to FILE when --out is given (sanitize-all.sh
// uses --out so no unsanitized content ever round-trips through a shell
// variable or command substitution).
//
// Exit codes (the caller branches on these -- identical to
// redact_struct.py so sanitize-all.sh's fail-closed logic ports
// unchanged):
//
//	0  success -- (possibly unchanged) document produced
//	2  parse failure -- the file is not valid JSON/YAML; the caller
//	   falls back to the free-text rules
//	3  unexpected error (unknown argument, redaction or re-encode
//	   failure after a successful parse) -- the caller fails closed
//	4  duplicate mapping members -- the caller FAILS CLOSED: the
//	   free-text rules cannot guarantee complete masking of what the
//	   parser decodes
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/jordigilh/kubernaut/pkg/shared/sanitization/mustgather"
)

// Supported document formats.
const (
	formatJSON = "json"
	formatYAML = "yaml"
	formatText = "text"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// options is the parsed command line.
type options struct {
	identity bool
	outPath  string
	format   string
}

// parseArgs validates the argument list; ok is false with a message on
// stderr for any unknown or malformed argument (exit-code 3 contract).
func parseArgs(args []string, stderr io.Writer) (options, bool) {
	opts := options{format: formatYAML}
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--identity":
			opts.identity = true
		case "--out":
			if i+1 >= len(args) {
				_, _ = fmt.Fprintln(stderr, "--out requires a path argument")
				return options{}, false
			}
			i++
			opts.outPath = args[i]
		case formatJSON, formatYAML, formatText:
			opts.format = arg
		default:
			_, _ = fmt.Fprintf(stderr, "unknown argument: %s\n", arg)
			return options{}, false
		}
	}
	return opts, true
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) (exit int) {
	defer func() {
		// Fail closed on any panic: an unsanitized document must never
		// be claimed sanitized (exit-code 3 contract).
		if r := recover(); r != nil {
			_, _ = fmt.Fprintf(stderr, "redaction failure: panic recovered: %v\n", r)
			exit = 3
		}
	}()

	opts, ok := parseArgs(args, stderr)
	if !ok {
		return 3
	}

	input, err := io.ReadAll(stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "read failure: %v\n", err)
		return 3
	}

	output, exitCode := redact(string(input), opts, stderr)
	if exitCode != 0 {
		return exitCode
	}

	if opts.outPath != "" {
		if err := os.WriteFile(opts.outPath, []byte(output), 0o600); err != nil {
			_, _ = fmt.Fprintf(stderr, "write failure: %v\n", err)
			return 3
		}
		return 0
	}
	if _, err := fmt.Fprint(stdout, output); err != nil {
		_, _ = fmt.Fprintf(stderr, "write failure: %v\n", err)
		return 3
	}
	return 0
}

// redact produces the masked document and the process exit code for the
// parsed options.
func redact(input string, opts options, stderr io.Writer) (string, int) {
	if opts.format == formatText {
		return mustgather.MaskFreeText(input), 0
	}
	var (
		output  string
		outcome mustgather.ParseOutcome
		err     error
	)
	switch opts.format {
	case formatJSON:
		output, outcome, err = mustgather.RedactJSON(input, opts.identity)
	default: // formatYAML
		output, outcome, err = mustgather.RedactYAML(input, opts.identity)
	}
	if err != nil {
		return "", exitForOutcome(outcome, err, stderr)
	}
	return output, 0
}

func exitForOutcome(outcome mustgather.ParseOutcome, err error, stderr io.Writer) int {
	switch outcome {
	case mustgather.OutcomeDuplicateMembers:
		_, _ = fmt.Fprintf(stderr, "duplicate mapping members: %v\n", err)
		return 4
	case mustgather.OutcomeParseFailure:
		_, _ = fmt.Fprintf(stderr, "parse failure: %v\n", err)
		return 2
	default:
		// Unexpected error after a successful parse: fail closed.
		_, _ = fmt.Fprintf(stderr, "redaction failure: %v\n", err)
		return 3
	}
}
