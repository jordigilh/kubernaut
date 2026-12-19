package tools

// llm_followup_answerer.go adapts the triager LLM (model.LLM, adk v2) to the
// FollowupAnswerer contract: one constrained GenerateContent call with an
// EMPTY tool set (no tools passed in the request), answering strictly from
// the assembled as-of-terminal context prompt (BR-INTERACTIVE-012 scope
// limits: no KA session, no live cluster reads, session_id never forwarded).
//
// The out-of-scope contract: the constrained prompt instructs the model to
// answer with the bare marker `OUT_OF_SCOPE` when the question falls outside
// the remediation's recorded scope; the adapter surfaces it as
// FollowupAnswer.OutOfScope so HandleFollowupQuery can withhold the answer
// from the client, refuse, and audit the refusal (UT-AF-2884-007).

import (
	"context"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// llmFollowupAnswerer runs the constrained follow-up LLM call.
type llmFollowupAnswerer struct {
	llm model.LLM
}

// NewLLMFollowupAnswerer builds a FollowupAnswerer over the configured
// triager LLM model. A nil model yields a nil interface: the follow-up
// class is then disabled fail-closed at wiring time.
func NewLLMFollowupAnswerer(llm model.LLM) FollowupAnswerer {
	if llm == nil {
		return nil
	}
	return &llmFollowupAnswerer{llm: llm}
}

// AnswerFollowup performs one GenerateContent turn with no tools.
func (a *llmFollowupAnswerer) AnswerFollowup(ctx context.Context, req FollowupAnswerRequest) (FollowupAnswer, error) {
	respIter := a.llm.GenerateContent(ctx, &model.LLMRequest{
		Contents: []*genai.Content{{
			Role:  "user",
			Parts: []*genai.Part{{Text: req.ContextPrompt}},
		}},
		// Empty tool set by construction: no Tools are attached to the
		// request, and the prompt forbids any tool use.
	}, false)
	var text string
	for resp, err := range respIter {
		if err != nil {
			return FollowupAnswer{}, err
		}
		if resp == nil || resp.Content == nil {
			continue
		}
		for _, part := range resp.Content.Parts {
			if part.Text != "" {
				text += part.Text
			}
		}
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "OUT_OF_SCOPE" {
		return FollowupAnswer{OutOfScope: true}, nil
	}
	return FollowupAnswer{Text: trimmed}, nil
}
