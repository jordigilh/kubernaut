/*
Copyright 2026 Kubernaut Contributors.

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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/alignment"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	kaconfig "github.com/jordigilh/kubernaut/internal/kubernautagent/config"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/investigator"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/parser"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	pkgconfig "github.com/jordigilh/kubernaut/pkg/kubernautagent/config"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/tools/alertmanager"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/tools/registry"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	"github.com/jordigilh/kubernaut/pkg/shared/backoff"
)

// Only the external HTTP peer is simulated. Client construction, request
// signing, profile resolution and response parsing use the production path.
type bedrockRoundTrip1582 func(*http.Request) (*http.Response, error)

func (f bedrockRoundTrip1582) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func bedrockPeer(model bedrockRoundTrip1582) *http.Transport {
	return bedrockTransport1582(model, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"AccessKeyId":"synthetic","SecretAccessKey":"test","Token":"session","Expiration":"2099-01-01T00:00:00Z"}`)
	})
}

// Exercise the real HTTP transport for the node agent. Only redirect the
// socket to loopback, preserving its target host, path and authorization.
func bedrockTransport1582(https http.RoundTripper, agent http.HandlerFunc) *http.Transport {
	server := httptest.NewServer(agent)
	DeferCleanup(server.Close)
	tr := &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) {
			return nil, fmt.Errorf("unexpected proxy lookup for Pod Identity")
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "169.254.170.23:80" {
				return nil, fmt.Errorf("unexpected dial to %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	tr.RegisterProtocol("https", https)
	return tr
}

func bedrockReply(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

const (
	bedrockKey1582     = "selected"
	bedrockClaude1582  = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	bedrockRuntime1582 = "openai.gpt-oss-20b-1:0"
	bedrockMantle1582  = "openai.gpt-oss-20b"
	podAgent1582       = "http://169.254.170.23/v1/credentials"
	roleARN1582        = "arn:aws:iam::123456789012:role/ka-test"
	podURIEnv1582      = "AWS_CONTAINER_CREDENTIALS_FULL_URI"
	podTokenEnv1582    = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"
	roleEnv1582        = "AWS_ROLE_ARN"
	webTokenEnv1582    = "AWS_WEB_IDENTITY_TOKEN_FILE"
	initialInput1582   = "initial input"
	lateTool1582       = "tool after finish"
	bedrockChatReply   = `{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"sunny"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11}}`
)

// InvokeModel carries each Claude event as a base64 JSON chunk in an AWS
// EventStream frame. The last two events arrive separately on Bedrock.
func claudeToolStream1582(mode string) *http.Response {
	var body strings.Builder
	encoder := eventstream.NewEncoder()
	emit := func(data string) {
		payload, err := json.Marshal(map[string][]byte{"bytes": []byte(data)})
		Expect(err).NotTo(HaveOccurred())
		msg := eventstream.Message{Payload: payload}
		msg.Headers.Set(":message-type", eventstream.StringValue("event"))
		msg.Headers.Set(":event-type", eventstream.StringValue("chunk"))
		msg.Headers.Set(":content-type", eventstream.StringValue("application/json"))
		Expect(encoder.Encode(&body, msg)).To(Succeed())
	}
	role := "assistant"
	if mode == "user role" {
		role = "user"
	}
	emit(fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_test","type":"message","role":%q,"content":[],"stop_reason":null,"usage":{"input_tokens":9,"output_tokens":1}}}`, role))
	exception, isException := strings.CutPrefix(mode, "exception:")
	code, isError := strings.CutPrefix(mode, "error:")
	switch {
	case isException:
		msg := eventstream.Message{Payload: []byte(`{"message":"fixture-private-value"}`)}
		msg.Headers.Set(":message-type", eventstream.StringValue("exception"))
		msg.Headers.Set(":exception-type", eventstream.StringValue(exception))
		msg.Headers.Set(":content-type", eventstream.StringValue("application/json"))
		Expect(encoder.Encode(&body, msg)).To(Succeed())
	case isError:
		emit(fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"fixture-private-value"}}`, code))
	case mode == "max_tokens" || mode == "end_turn":
		emit(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		emit(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}`)
		emit(`{"type":"content_block_stop","index":0}`)
		emit(fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":24096}}`, mode))
		emit(`{"type":"message_stop"}`)
	case mode == "refusal":
		emit(`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null},"usage":{"output_tokens":2}}`)
		emit(`{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":9,"outputTokenCount":2}}`)
	default:
		const finish = `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":8}}`
		if mode == lateTool1582 {
			emit(finish)
		}
		initial := "{}"
		if mode == "conflicting input" || mode == initialInput1582 {
			initial = `{"filter":"previous"}`
		}
		emit(fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"first","name":"ping","input":%s}}`, initial))
		fragments := []string{"{}"}
		switch mode {
		case "no arguments", initialInput1582:
			fragments = nil
		case "split object":
			fragments = []string{"{", "}"}
		case "broken input":
			fragments = []string{`{"filter":`, "["}
		case "two values":
			fragments = []string{"{}", "{}"}
		case "unindexed delta":
			emit(`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{}"}}`)
			fragments = nil
		case "object delta":
			emit(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":{}}}`)
			fragments = nil
		}
		for _, part := range fragments {
			emit(fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, part))
		}
		if mode == "unknown event" {
			emit(`{"type":"future_event","data":"fixture-private-value"}`)
		}
		if mode != "open block" {
			emit(`{"type":"content_block_stop","index":0}`)
		}
		if mode != lateTool1582 {
			emit(finish)
		}
		if mode != "missing stop" {
			emit(`{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":9,"outputTokenCount":8}}`)
		}
	}
	resp := bedrockReply(body.String())
	resp.Header.Set("Content-Type", "application/vnd.amazon.eventstream")
	return resp
}

func bedrockTestClient1582(ctx context.Context, model string) llm.Client {
	auth := pkgconfig.BedrockAuthAPIKey
	if model == bedrockClaude1582 {
		auth = pkgconfig.BedrockAuthPodIdentity
	}
	cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockAuth: %q, bedrockRegion: us-east-1}\n", model, auth))
	Expect(err).NotTo(HaveOccurred())
	if auth == pkgconfig.BedrockAuthAPIKey {
		cfg.AI.LLM.APIKey = bedrockKey1582
	}
	client, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(client.Close)
	return client
}

func checkBedrockToolSchemas1582(r *http.Request, model string, offered []llm.ToolDefinition) json.RawMessage {
	GinkgoHelper()
	var body struct {
		Tools []struct {
			Name     string
			Schema   json.RawMessage `json:"input_schema"`
			Function struct {
				Name       string
				Parameters json.RawMessage
			}
		}
		Messages []json.RawMessage
	}
	Expect(json.NewDecoder(r.Body).Decode(&body)).To(Succeed())
	Expect(body.Tools).To(HaveLen(len(offered)))
	for i, tool := range body.Tools {
		name, schema := tool.Function.Name, tool.Function.Parameters
		if model == bedrockClaude1582 {
			name, schema = tool.Name, tool.Schema
		}
		Expect(name).To(Equal(offered[i].Name))
		expected := offered[i].Parameters
		if len(expected) == 0 {
			expected = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		Expect(schema).To(MatchJSON(expected), name)
	}
	Expect(body.Messages).NotTo(BeEmpty())
	return body.Messages[len(body.Messages)-1]
}

type bedrockRecordingTool struct{ calls atomic.Int32 }

func (*bedrockRecordingTool) Name() string        { return "lookup" }
func (*bedrockRecordingTool) Description() string { return "Look up a synthetic city" }
func (*bedrockRecordingTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`)
}
func (t *bedrockRecordingTool) Execute(context.Context, json.RawMessage) (string, error) {
	t.calls.Add(1)
	return "sunny", nil
}

// The SDK refreshes expired credentials on a worker goroutine. Record what
// each peer received and assert from the spec goroutine after both calls.
type workloadPeer1582 struct {
	mu         sync.Mutex
	exchanges  []string
	signatures []string
}

func (p *workloadPeer1582) serveAgent(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	auth := r.Header.Get("Authorization")
	p.exchanges = append(p.exchanges, "http://"+r.Host+r.URL.RequestURI()+" "+auth)
	_, _ = fmt.Fprintf(w, `{"AccessKeyId":%q,"SecretAccessKey":"test","Token":"session","Expiration":"2020-01-01T00:00:00Z"}`, auth)
}

func (p *workloadPeer1582) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	auth := r.Header.Get("Authorization")
	switch r.URL.Host {
	case "sts.us-east-1.amazonaws.com":
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		token := r.Form.Get("WebIdentityToken")
		p.exchanges = append(p.exchanges, strings.Join([]string{r.URL.Scheme, r.Form.Get("Action"), r.Form.Get("RoleArn"), token}, " "))
		resp := bedrockReply(fmt.Sprintf(`<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>test</SecretAccessKey><SessionToken>session</SessionToken><Expiration>2020-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, token))
		resp.Header.Set("Content-Type", "text/xml")
		return resp, nil
	case "bedrock-runtime.us-east-1.amazonaws.com":
		p.signatures = append(p.signatures, auth)
		return bedrockReply(`{"id":"msg_reply","role":"assistant","type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`), nil
	default:
		return nil, fmt.Errorf("unexpected host %q", r.URL.Host)
	}
}

func injectIdentity1582(mode string) (source, token string) {
	if mode == pkgconfig.BedrockAuthIRSA {
		GinkgoT().Setenv(podURIEnv1582, "")
		GinkgoT().Setenv(podTokenEnv1582, "")
		GinkgoT().Setenv(roleEnv1582, roleARN1582)
		GinkgoT().Setenv(webTokenEnv1582, writeProfileKey2515("projected"))
		return roleEnv1582, webTokenEnv1582
	}
	return podURIEnv1582, podTokenEnv1582
}

var _ = Describe("BR-AI-086, BR-AI-090 Bedrock client wiring", Serial, func() {
	BeforeEach(func() {
		base := http.DefaultTransport
		DeferCleanup(func() { http.DefaultTransport = base })
		for _, pair := range os.Environ() {
			if name, _, _ := strings.Cut(pair, "="); strings.HasPrefix(name, "AWS_") {
				GinkgoT().Setenv(name, "")
			}
		}
		for k, v := range map[string]string{
			podURIEnv1582: podAgent1582, podTokenEnv1582: writeProfileKey2515("projected"),
			"ANTHROPIC_API_KEY": "unused", "ANTHROPIC_AUTH_TOKEN": "unused",
			"ANTHROPIC_BASE_URL": "https://other.invalid", "AWS_REGION": "us-east-2",
		} {
			GinkgoT().Setenv(k, v)
		}
	})

	for _, mode := range []string{pkgconfig.BedrockAuthPodIdentity, pkgconfig.BedrockAuthIRSA} {
		Describe(mode, func() {
			var cfg *kaconfig.Config
			var source, token string

			BeforeEach(func() {
				source, token = injectIdentity1582(mode)
				var err error
				cfg, err = kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockRegion: us-east-1, bedrockAuth: %s}\n", bedrockClaude1582, mode))
				Expect(err).NotTo(HaveOccurred())
				home := GinkgoT().TempDir()
				GinkgoT().Setenv("HOME", home)
				Expect(os.Mkdir(filepath.Join(home, ".aws"), 0o700)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(home, ".aws", "credentials"), []byte("[default]\naws_access_key_id=ambient\naws_secret_access_key=unused\n"), 0o600)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(home, ".aws", "config"), []byte("[default]\nregion=us-west-2\ncredential_process=must-never-run\n"), 0o600)).To(Succeed())
			})

			It("IT-KA-1582-014 rejects each conflicting or missing source on startup and reload", func(ctx SpecContext) {
				active, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
				Expect(err).NotTo(HaveOccurred())
				swap, err := llm.NewSwappableClient(active, bedrockClaude1582)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(swap.Close)
				before := swap.Snapshot()
				doc := fmt.Sprintf("model: %q\n", bedrockClaude1582)
				rt, err := kaconfig.LoadLLMRuntime([]byte(doc))
				Expect(err).NotTo(HaveOccurred())
				reload := llmRuntimeReloadCallback(cfg, swap, logr.Discard(), nil, rt)
				reject := func(name, value string) {
					GinkgoHelper()
					By("checking " + name)
					previous := os.Getenv(name)
					GinkgoT().Setenv(name, value)
					_, buildErr := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
					for _, failure := range []error{buildErr, reload(doc)} {
						Expect(failure).To(MatchError(And(ContainSubstring(mode), ContainSubstring(name), Not(ContainSubstring("private-fixture")))))
					}
					Expect(swap.Snapshot()).To(BeIdenticalTo(before))
					GinkgoT().Setenv(name, previous)
				}
				reject(source, "")
				reject(token, "")
				reject(token, filepath.Join(GinkgoT().TempDir(), "missing"))
				if mode == pkgconfig.BedrockAuthPodIdentity {
					reject(source, "https://private-fixture.invalid")
				}
				for _, name := range []string{
					"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK",
					"AWS_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SECURITY_TOKEN", "AWS_ROLE_SESSION_NAME", "AWS_ENDPOINT_URL_BEDROCK",
					"AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
					"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE",
					"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_STS", "AWS_ENDPOINT_URL_BEDROCK_RUNTIME", "AWS_CA_BUNDLE",
					podURIEnv1582, podTokenEnv1582, roleEnv1582, webTokenEnv1582,
				} {
					if name != source && name != token {
						reject(name, "private-fixture")
					}
				}
				GinkgoT().Setenv(source, "")
				GinkgoT().Setenv(token, "")
				_, err = buildLLMClientFromConfig(ctx, cfg.AI.LLM)
				Expect(err).To(MatchError(ContainSubstring(source)))
				// A Chat base cannot mask a phase with missing workload credentials.
				base, err := kaconfig.Load([]byte("ai:\n  llm: {provider: bedrock, bedrockRegion: us-east-1, bedrockAuth: apiKey}\n"))
				Expect(err).NotTo(HaveOccurred())
				chatDoc := fmt.Sprintf("model: %q\napiKeyFile: %q\n", bedrockRuntime1582, writeProfileKey2515("selected"))
				chatRT, err := kaconfig.LoadLLMRuntime([]byte(chatDoc))
				Expect(err).NotTo(HaveOccurred())
				chat, _ := buildLLMClients(base, chatRT, logr.Discard())
				DeferCleanup(chat.Close)
				prior := chat.Snapshot()
				phase := fmt.Sprintf("phaseModels:\n  rca: {provider: bedrock, model: %q, bedrockRegion: us-east-1, bedrockAuth: %s}\n", bedrockClaude1582, mode)
				reloadChat := llmRuntimeReloadCallback(base, chat, logr.Discard(), nil, chatRT)
				Expect(reloadChat(chatDoc + phase)).To(MatchError(ContainSubstring(source)))
				Expect(chat.Snapshot()).To(BeIdenticalTo(prior))
			})

			It("IT-KA-1582-015 re-reads the projected token after expiry without rebuilding", func(ctx SpecContext) {
				peer := &workloadPeer1582{}
				http.DefaultTransport = bedrockTransport1582(peer, peer.serveAgent)
				client, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(client.Close)
				Expect(peer.exchanges).To(BeEmpty())
				prefix := podAgent1582 + " "
				if mode == pkgconfig.BedrockAuthIRSA {
					prefix = "https AssumeRoleWithWebIdentity " + roleARN1582 + " "
				}
				for i, value := range []string{"firstToken", "rotatedToken"} {
					Expect(os.WriteFile(os.Getenv(token), []byte(value), 0o600)).To(Succeed())
					_, err = client.Chat(ctx, helloChatRequest())
					Expect(err).NotTo(HaveOccurred())
					Expect(peer.exchanges).To(HaveLen(i + 1))
					Expect(peer.exchanges[i]).To(Equal(prefix + value))
					Expect(peer.signatures).To(HaveLen(i + 1))
					Expect(peer.signatures[i]).To(HavePrefix("AWS4-HMAC-SHA256 Credential=" + value + "/"))
				}
			})
		})
	}

	DescribeTable("IT-KA-1582-005 validates a complete Bedrock tool turn before investigation dispatch",
		func(ctx SpecContext, id, name, arguments, finish string, wantCalls int32) {
			cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockAuth: apiKey, bedrockRegion: us-east-1}\n", bedrockRuntime1582))
			Expect(err).NotTo(HaveOccurred())
			cfg.AI.LLM.APIKey = bedrockKey1582
			first := true
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				if !first {
					var body struct {
						Messages []struct {
							Role    string `json:"role"`
							ID      string `json:"tool_call_id"`
							Content string `json:"content"`
						} `json:"messages"`
					}
					Expect(json.NewDecoder(r.Body).Decode(&body)).To(Succeed())
					results := map[string]string{}
					for _, message := range body.Messages {
						if message.Role == "tool" {
							results[message.ID] = message.Content
						}
					}
					Expect(results).To(Equal(map[string]string{"one": "sunny", "two": "sunny"}))
					return bedrockReply(bedrockChatReply), nil
				}
				first = false
				return bedrockReply(fmt.Sprintf(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Boston\"}"}},{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":%q}]}`, id, name, arguments, finish)), nil
			})
			client, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(client.Close)
			tool := &bedrockRecordingTool{}
			reg := registry.New()
			reg.Register(tool)
			builder, err := prompt.NewBuilder()
			Expect(err).NotTo(HaveOccurred())
			inv := investigator.New(investigator.Config{Client: client, Builder: builder, ResultParser: parser.NewResultParser(), AuditStore: audit.NopAuditStore{}, Logger: logr.Discard(), MaxTurns: 2, ModelName: bedrockRuntime1582, Registry: reg, PhaseTools: katypes.PhaseToolMap{katypes.PhaseRCA: {tool.Name()}}})
			_, err = inv.RunInteractiveTurn(ctx, helloChatRequest().Messages, "bedrock-1582")
			Expect(tool.calls.Load()).To(Equal(wantCalls))
			if wantCalls == 0 {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
		Entry("two valid calls", "two", "lookup", `{"city":"Paris"}`, "tool_calls", int32(2)),
		Entry("unknown sibling", "two", "unavailable", "{}", "tool_calls", int32(0)),
		Entry("unexpected sibling argument", "two", "lookup", `{"city":"Paris","other":true}`, "tool_calls", int32(0)),
		Entry("required argument missing", "two", "lookup", "{}", "tool_calls", int32(0)),
		Entry("broken arguments", "two", "lookup", "{", "tool_calls", int32(0)),
		Entry("duplicate call ID", "one", "lookup", `{"city":"Paris"}`, "tool_calls", int32(0)),
		Entry("truncated reply", "two", "lookup", `{"city":"Paris"}`, "length", int32(0)),
	)

	const (
		chatStart1582 = "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n"
		first1582     = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"first","function":{"name":"ping","arguments":"{"}}]},"index":0,"finish_reason":null}]}` + "\n\ndata: "
		last1582      = `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"index":0,"finish_reason":"tool_calls"}]}`
	)
	DescribeTable("IT-KA-1582-006, UT-KA-1582-006 checks full and streamed tool handoff before returning the turn",
		func(ctx SpecContext, model, body string, stream, valid bool) {
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				if stream && model == bedrockClaude1582 {
					Expect(r.URL.Path).To(Equal("/model/" + model + "/invoke-with-response-stream"))
					return claudeToolStream1582(body), nil
				}
				if stream {
					resp := bedrockReply(chatStart1582 + "data: " + body + "\n\ndata: [DONE]\n\n")
					resp.Header.Set("Content-Type", "text/event-stream")
					return resp, nil
				}
				return bedrockReply(body), nil
			})
			c := bedrockTestClient1582(ctx, model)
			var err error
			req := helloChatRequest()
			req.Tools = []llm.ToolDefinition{{Name: "ping", Description: "Synthetic ping", Parameters: json.RawMessage(`{"type":"object"}`)}}
			var res llm.ChatResponse
			var done bool
			if stream {
				res, err = c.StreamChat(ctx, req, func(evt llm.ChatStreamEvent) error { done = evt.Done; return nil })
			} else {
				res, err = c.Chat(ctx, req)
			}
			if valid {
				Expect(err).NotTo(HaveOccurred())
				Expect(res.ToolCalls).To(HaveLen(1))
				Expect(res.ToolCalls[0].ID).To(Equal("first"))
				want := "{}"
				if body == initialInput1582 {
					want = `{"filter":"previous"}`
				}
				Expect(res.ToolCalls[0].Arguments).To(MatchJSON(want))
				Expect(done).To(Equal(stream))
				return
			}
			Expect(err).To(HaveOccurred())
			Expect(res.ToolCalls).To(BeEmpty())
			Expect(done).To(BeFalse())
		},
		Entry("Claude user role", bedrockClaude1582, `{"id":"msg_user","role":"user","type":"message","content":[{"type":"tool_use","id":"first","name":"ping","input":{}}],"stop_reason":"tool_use"}`, false, false),
		Entry("Claude stream user role", bedrockClaude1582, "user role", true, false),
		Entry("Chat user role", bedrockRuntime1582, `{"choices":[{"message":{"role":"user","tool_calls":[{"id":"first","function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, false, false),
		Entry("Chat stream user role", bedrockRuntime1582, strings.Replace(first1582, `"tool_calls":`, `"role":"user","tool_calls":`, 1)+last1582, true, false),
		Entry("Claude complete", bedrockClaude1582, "complete", true, true),
		Entry("Claude tool after finish", bedrockClaude1582, lateTool1582, true, false),
		Entry("Claude no argument deltas", bedrockClaude1582, "no arguments", true, true),
		Entry("Claude split object", bedrockClaude1582, "split object", true, true),
		Entry("Claude broken input", bedrockClaude1582, "broken input", true, false),
		Entry("Claude two values", bedrockClaude1582, "two values", true, false),
		Entry("Claude conflicting input", bedrockClaude1582, "conflicting input", true, false),
		Entry("Claude initial input", bedrockClaude1582, initialInput1582, true, true),
		Entry("Claude unindexed delta", bedrockClaude1582, "unindexed delta", true, false),
		Entry("Claude object delta", bedrockClaude1582, "object delta", true, false),
		Entry("Claude missing final event", bedrockClaude1582, "missing stop", true, false),
		Entry("Claude unclosed tool", bedrockClaude1582, "open block", true, false),
		Entry("Chat valid fragments", bedrockRuntime1582, first1582+last1582, true, true),
		Entry("Runtime switches choices", bedrockRuntime1582, first1582+strings.Replace(last1582, `"index":0,"finish_reason"`, `"index":1,"finish_reason"`, 1), true, false),
		Entry("Mantle starts another choice", bedrockMantle1582, strings.Replace(first1582, `"index":0,"finish_reason"`, `"index":1,"finish_reason"`, 1)+last1582, true, false),
		Entry("Chat missing choice index", bedrockRuntime1582, first1582+strings.Replace(last1582, `"index":0,"finish_reason"`, `"finish_reason"`, 1), true, false),
		Entry("Chat replaced identity", bedrockRuntime1582, first1582+strings.Replace(last1582, `"index":0`, `"index":0,"id":"second"`, 1), true, false),
		Entry("Chat fragment missing index", bedrockRuntime1582, first1582+strings.Replace(last1582, `"index":0,`, "", 1), true, false),
		Entry("Chat replaced name", bedrockRuntime1582, strings.Replace(first1582, `"name":"ping"`, `"name":"other"`, 1)+strings.Replace(last1582, `"arguments":"}"`, `"name":"ping","arguments":"}"`, 1), true, false),
		Entry("Chat service error", bedrockRuntime1582, first1582+last1582+"\n\ndata: "+`{"error":{"message":"synthetic","type":"server_error"}}`, true, false),
		Entry("Chat invalid late delta", bedrockRuntime1582, first1582+last1582+"\n\ndata: "+`{"choices":[{"index":0,"delta":{"content":"unexpected"}}]}`, true, false),
		Entry("Claude limit", bedrockClaude1582, `{"id":"msg_limit","role":"assistant","type":"message","content":[{"type":"tool_use","id":"first","name":"ping","input":{}}],"stop_reason":"max_tokens"}`, false, false),
		Entry("Chat non-object", bedrockRuntime1582, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"first","function":{"name":"ping","arguments":"[]"}}]},"finish_reason":"tool_calls"}]}`, false, false),
		Entry("Chat stream bad stop", bedrockMantle1582, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"first","function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"content_filter"}]}`, true, false),
		Entry("Chat stream missing ID", bedrockRuntime1582, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, true, false),
		Entry("Chat stream parameterless tool", bedrockRuntime1582, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"first","function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, true, true),
	)

	It("IT-KA-1582-001 rotates the key file but rejects a model change on reload", func(ctx SpecContext) {
		cfg, err := kaconfig.Load([]byte("ai:\n  llm: {provider: bedrock, bedrockAuth: apiKey, bedrockRegion: us-east-1}\n"))
		Expect(err).NotTo(HaveOccurred())
		path := writeProfileKey2515("first")
		doc := fmt.Sprintf("model: %q\napiKeyFile: %q\n", bedrockRuntime1582, path)
		rt, err := kaconfig.LoadLLMRuntime([]byte(doc))
		Expect(err).NotTo(HaveOccurred())
		resolveLLMCredentials(cfg, rt, logr.Discard())
		Expect(rt.APIKey).To(BeEmpty())
		Expect(cfg.Validate()).To(Succeed())
		Expect(rt.Validate(cfg.AI.LLM.Provider)).To(Succeed())
		var keys []string
		http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
			keys = append(keys, r.Header.Get("Authorization"))
			return bedrockReply(bedrockChatReply), nil
		})
		swap, phases := buildLLMClients(cfg, rt, logr.Discard())
		Expect(phases).To(BeEmpty())
		DeferCleanup(swap.Close)
		reload := llmRuntimeReloadCallback(cfg, swap, logr.Discard(), nil, rt)
		_, err = swap.Chat(ctx, helloChatRequest())
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, []byte("second\n"), 0o600)).To(Succeed())
		Expect(reload(doc + "# key rotation 2\n")).To(Succeed())
		Expect(os.WriteFile(path, nil, 0o600)).To(Succeed())
		Expect(reload(doc)).To(MatchError(ContainSubstring("empty")))
		Expect(reload(strings.Replace(doc, bedrockRuntime1582, bedrockMantle1582, 1))).To(MatchError(ContainSubstring("restart")))
		_, err = swap.Chat(ctx, helloChatRequest())
		Expect(err).NotTo(HaveOccurred())
		Expect(keys).To(Equal([]string{"Bearer first", "Bearer second"}))
	})

	It("IT-KA-1582-001 reads a dedicated alignment key again only at startup", func(ctx SpecContext) {
		cfg := kaconfig.DefaultConfig()
		cfg.AI.LLM.Provider = "bedrock"
		cfg.AI.LLM.BedrockRegion = "us-east-1"
		cfg.AI.LLM.BedrockAuth = pkgconfig.BedrockAuthAPIKey
		baseDoc := fmt.Sprintf("model: %q\napiKeyFile: %q\n", bedrockRuntime1582, writeProfileKey2515("base"))
		rt, err := kaconfig.LoadLLMRuntime([]byte(baseDoc))
		Expect(err).NotTo(HaveOccurred())
		shadow := cfg.AI.LLM
		shadow.Model = bedrockMantle1582
		shadow.APIKeyFile = writeProfileKey2515("before")
		cfg.AI.AlignmentCheck.Enabled = true
		cfg.AI.AlignmentCheck.LLM = &shadow
		var keys []string
		http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
			keys = append(keys, r.Header.Get("Authorization"))
			return bedrockReply(strings.Replace(bedrockChatReply, "sunny", `{\"suspicious\":false}`, 1)), nil
		})
		base, _ := buildLLMClients(cfg, rt, logr.Discard())
		DeferCleanup(base.Close)
		build := func() *alignment.Evaluator {
			_, _, evaluator, _ := buildAlignmentStack(cfg, rt, base, registry.New(), audit.NopAuditStore{}, logr.Discard())
			Expect(evaluator).NotTo(BeNil())
			return evaluator
		}
		original := build()
		Expect(os.WriteFile(shadow.APIKeyFile, []byte("after"), 0o600)).To(Succeed())
		reload := llmRuntimeReloadCallback(cfg, base, logr.Discard(), nil, rt)
		Expect(reload(baseDoc + "# rotated\n")).To(Succeed())
		step := alignment.Step{Kind: alignment.StepKindToolResult, Content: "hello"}
		_ = original.EvaluateStep(ctx, step)
		_ = build().EvaluateStep(ctx, step)
		Expect(keys).To(Equal([]string{"Bearer before", "Bearer after"}))
	})

	It("IT-KA-1582-002 signs Claude and preserves thinking across a tool turn", func(ctx SpecContext) {
		cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm:\n    provider: bedrock\n    model: %q\n    bedrockRegion: us-east-1\n    bedrockAuth: podIdentity\n    reasoning: {enabled: true, budgetTokens: 1024}\n", bedrockClaude1582))
		Expect(err).NotTo(HaveOccurred())
		var calls int
		http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
			calls++
			Expect(r.URL.Host).To(Equal("bedrock-runtime.us-east-1.amazonaws.com"))
			Expect(r.URL.Path).To(Equal("/model/" + bedrockClaude1582 + "/invoke"))
			Expect(r.Header.Get("Authorization")).To(And(HavePrefix("AWS4-HMAC-SHA256 Credential=synthetic/"), ContainSubstring("/us-east-1/bedrock/aws4_request")))
			Expect(r.Header.Get("X-Amz-Security-Token")).To(Equal("session"))
			Expect(r.Header.Get("X-Api-Key")).To(BeEmpty())
			body, readErr := io.ReadAll(r.Body)
			Expect(readErr).NotTo(HaveOccurred())
			Expect(string(body)).To(ContainSubstring(`"anthropic_version":"bedrock-2023-05-31"`))
			Expect(string(body)).To(ContainSubstring(`"budget_tokens":1024`))
			if calls == 1 {
				return bedrockReply(`{"id":"msg_test","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"check","signature":"opaque"},{"type":"tool_use","id":"toolu_test","name":"lookup","input":{"city":"Boston"}}],"stop_reason":"tool_use","usage":{"input_tokens":12,"output_tokens":8}}`), nil
			}
			Expect(string(body)).To(ContainSubstring(`"signature":"opaque"`))
			Expect(string(body)).To(ContainSubstring(`"tool_use_id":"toolu_test"`))
			return bedrockReply(`{"id":"msg_result","type":"message","role":"assistant","content":[{"type":"text","text":"sunny"}],"stop_reason":"end_turn","usage":{"input_tokens":25,"output_tokens":2}}`), nil
		})
		doc := fmt.Sprintf("model: %q\n", bedrockClaude1582)
		rt, err := kaconfig.LoadLLMRuntime([]byte(doc))
		Expect(err).NotTo(HaveOccurred())
		resolveLLMCredentials(cfg, rt, logr.Discard())
		Expect(cfg.Validate()).To(Succeed())
		Expect(rt.Validate(cfg.AI.LLM.Provider)).To(Succeed())
		client, phases := buildLLMClients(cfg, rt, logr.Discard())
		Expect(phases).To(BeEmpty())
		DeferCleanup(client.Close)
		req := helloChatRequest()
		req.Tools = []llm.ToolDefinition{{Name: "lookup", Description: "Look up weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}}
		first, err := client.Chat(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.ToolCalls).To(HaveLen(1))
		Expect(first.FinishReason).To(Equal(llm.FinishReasonToolCalls))
		req.Messages = append(req.Messages, first.Message, llm.Message{Role: "tool", ToolCallID: first.ToolCalls[0].ID, Content: "sunny"})
		final, err := client.Chat(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(final.Message.Content).To(Equal("sunny"))
		Expect(final.Usage.TotalTokens).To(Equal(27))
		GinkgoT().Setenv("AWS_BEARER_TOKEN_BEDROCK", "unrelated")
		_, err = buildLLMClientFromConfig(ctx, cfg.AI.LLM)
		Expect(err).To(MatchError(ContainSubstring("AWS_BEARER_TOKEN_BEDROCK")))
		reload := llmRuntimeReloadCallback(cfg, client, logr.Discard(), nil, rt)
		Expect(reload(doc)).To(MatchError(ContainSubstring("AWS_BEARER_TOKEN_BEDROCK")))
		// The last signed client stays active after a failed reload.
		_, err = client.Chat(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal(3))
	})

	DescribeTable("IT-KA-1582-016 retries truncated Claude answers within the current route limit",
		func(ctx SpecContext, budget, first, retry int, stream bool) {
			cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm:\n    provider: bedrock\n    bedrockRegion: us-east-1\n    bedrockAuth: podIdentity\n    reasoning: {enabled: true, budgetTokens: %d}\n", budget))
			Expect(err).NotTo(HaveOccurred())
			rt := &kaconfig.LLMRuntimeConfig{Model: bedrockClaude1582}
			var totals []int
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				var request struct {
					Max      int `json:"max_tokens"`
					Thinking struct {
						Budget int `json:"budget_tokens"`
					} `json:"thinking"`
				}
				Expect(json.NewDecoder(r.Body).Decode(&request)).To(Succeed())
				Expect(request.Thinking.Budget).To(Equal(budget))
				totals = append(totals, request.Max)
				stop := "max_tokens"
				if len(totals) > 1 {
					stop = "end_turn"
				}
				if stream {
					return claudeToolStream1582(stop), nil
				}
				return bedrockReply(fmt.Sprintf(`{"id":"msg_test","type":"message","role":"assistant","content":[{"type":"text","text":"answer"}],"stop_reason":%q,"usage":{"input_tokens":9,"output_tokens":%d}}`, stop, first)), nil
			})
			client, _ := buildLLMClients(cfg, rt, logr.Discard())
			DeferCleanup(client.Close)
			builder, err := prompt.NewBuilder()
			Expect(err).NotTo(HaveOccurred())
			inv := investigator.New(investigator.Config{
				Client: client, Builder: builder, ResultParser: parser.NewResultParser(),
				AuditStore: audit.NopAuditStore{}, Logger: logr.Discard(), MaxTurns: 2,
				ModelName: bedrockClaude1582, Registry: registry.New(),
			})
			var callCtx context.Context = ctx
			if stream {
				callCtx = session.WithEventSink(ctx, make(chan session.InvestigationEvent, 32))
			}
			result, err := inv.RunInteractiveTurn(callCtx, helloChatRequest().Messages, "bedrock-truncated")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeAssignableToTypeOf(&investigator.TextResult{}))
			Expect(totals).To(Equal([]int{first, retry}))
		},
		Entry("at the generic cap", 16384, 20480, 21333, false),
		Entry("above the generic cap", 20000, 21333, 21333, false),
		Entry("one answer token", 21332, 21333, 21333, false),
		Entry("stream keeps headroom", 20000, 24096, 28192, true),
	)

	DescribeTable("IT-KA-1582-007, UT-KA-1582-007 applies Bedrock Claude thinking after runtime options",
		func(ctx SpecContext, reasoning string, requested, wantBudget, wantMax int, stream bool) {
			cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm:\n    provider: bedrock\n    bedrockRegion: us-east-1\n    bedrockAuth: podIdentity\n    reasoning: {%s}\n", reasoning))
			Expect(err).NotTo(HaveOccurred())
			rt, err := kaconfig.LoadLLMRuntime(fmt.Appendf(nil, "model: %q\ntemperature: 0\n", bedrockClaude1582))
			Expect(err).NotTo(HaveOccurred())
			resolveLLMCredentials(cfg, rt, logr.Discard())
			Expect(cfg.Validate()).To(Succeed())
			Expect(rt.Validate(cfg.AI.LLM.Provider)).To(Succeed())
			var wire struct {
				Max         int      `json:"max_tokens"`
				Temperature *float64 `json:"temperature"`
				Thinking    struct {
					Budget int `json:"budget_tokens"`
				} `json:"thinking"`
			}
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				Expect(json.NewDecoder(r.Body).Decode(&wire)).To(Succeed())
				if stream {
					return claudeToolStream1582("complete"), nil
				}
				return bedrockReply(`{"id":"msg_reply","role":"assistant","type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`), nil
			})
			client, _ := buildLLMClients(cfg, rt, logr.Discard())
			DeferCleanup(client.Close)
			pin := client.Pin()
			Expect(pin.RuntimeParams.Temperature).To(HaveValue(Equal(0.0)))
			req := helloChatRequest()
			req.Options.MaxTokens = requested
			if wantBudget > 21332 {
				// Higher budgets belong to a streamed call, never a reusable profile.
				req.Options.Reasoning = &llm.ReasoningRequest{Enabled: true, BudgetTokens: wantBudget}
			}
			if stream {
				req.Tools = []llm.ToolDefinition{{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)}}
				llm.ApplyTemperature(&req.Options, pin.RuntimeParams)
				_, err = pin.Client.StreamChat(ctx, req, func(llm.ChatStreamEvent) error { return nil })
			} else {
				_, err = llm.ChatWithParams(ctx, pin.Client, req, pin.RuntimeParams)
			}
			if wantMax == 0 {
				Expect(err).To(HaveOccurred())
				Expect(llm.IsRetryable(err)).To(BeFalse())
				Expect(wire.Max).To(BeZero())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(wire.Max).To(Equal(wantMax))
			Expect(wire.Thinking.Budget).To(Equal(wantBudget))
			if wantBudget > 0 {
				Expect(wire.Temperature).To(BeNil())
			} else {
				Expect(wire.Temperature).To(HaveValue(Equal(0.0)))
			}
		},
		Entry("implicit high", "enabled: true", 0, 10000, 14096, false),
		Entry("medium streamed", "enabled: true, effort: medium", 0, 5000, 9096, true),
		Entry("explicit total cap", "enabled: true, budgetTokens: 1024", 2400, 1024, 2400, false),
		Entry("explicit total cap streamed", "enabled: true, budgetTokens: 1024", 2400, 1024, 2400, true),
		Entry("budget exhausts cap", "enabled: true, budgetTokens: 2048", 2048, 2048, 0, false),
		Entry("caller cap stays strict", "enabled: true, budgetTokens: 20000", 16384, 20000, 0, false),
		Entry("budget above cap", "enabled: true", 4096, 10000, 0, true),
		Entry("last valid profile budget", "enabled: true, budgetTokens: 21332", 0, 21332, 21333, false),
		Entry("maximum regular reply", "enabled: true, budgetTokens: 20000", 0, 20000, 21333, false),
		Entry("streaming required", "enabled: false", 0, 22000, 0, false),
		Entry("maximum streamed reply", "enabled: false", 0, 63000, 64000, true),
		Entry("disabled preserves zero", "enabled: false", 0, 0, 4096, false),
		Entry("minimal preserves zero", "enabled: true, effort: minimal", 0, 0, 4096, true),
	)

	// Runtime sends [DONE] after usage. The equivalent Mantle stream ends at
	// the usage frame. These shapes were checked against both live endpoints.
	const (
		text1582 = chatStart1582 + "data: " + `{"choices":[{"index":0,"delta":{"content":"sun"},"finish_reason":null}]}` + "\n\n" +
			"data: " + `{"choices":[{"index":0,"delta":{"content":"ny"},"finish_reason":null}]}` + "\n\n"
		finish1582 = "data: " + `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
		usage1582  = "data: " + `{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11}}` + "\n\n"
		done1582   = "data: [DONE]\n\n"
	)
	for _, model := range []string{bedrockClaude1582, bedrockRuntime1582, bedrockMantle1582} {
		Describe(model, func() {
			DescribeTable("IT-KA-1582-012 rejects an invalid sibling before sending a request",
				func(ctx SpecContext, schema, reason string) {
					requests := 0
					http.DefaultTransport = bedrockPeer(func(*http.Request) (*http.Response, error) {
						requests++
						return bedrockReply(bedrockChatReply), nil
					})
					client := bedrockTestClient1582(ctx, model)
					req := helloChatRequest()
					req.Tools = []llm.ToolDefinition{
						{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)},
						{Name: "bad_offer", Parameters: json.RawMessage(schema)},
					}
					callbacks := 0
					_, regularErr := client.Chat(ctx, req)
					_, streamErr := client.StreamChat(ctx, req, func(llm.ChatStreamEvent) error { callbacks++; return nil })
					Expect(requests).To(BeZero())
					Expect(callbacks).To(BeZero())
					for _, err := range []error{regularErr, streamErr} {
						Expect(err).To(HaveOccurred())
						Expect(llm.IsRetryable(err)).To(BeFalse())
						Expect(err.Error()).To(And(ContainSubstring("bad_offer"), ContainSubstring(reason)))
						Expect(err.Error()).NotTo(ContainSubstring("fixture-private-value"))
					}
				},
				Entry("broken JSON", `{"description":"fixture-private-value",`, "invalid JSON"),
				Entry("invalid keyword", `{"type":"object","properties":"fixture-private-value"}`, "keyword"),
				Entry("unresolved reference", `{"type":"object","$ref":"#/$defs/fixture-private-value"}`, "resolve"),
				Entry("non-object input", `{"type":"array"}`, "object"),
			)

			DescribeTable("IT-KA-1582-013 preserves every tool constraint on proposal and replay",
				func(ctx SpecContext, stream bool) {
					alerts := alertmanager.NewAllTools(nil)[0]
					Expect(alerts.Name()).To(Equal("get_alerts"))
					req := helloChatRequest()
					req.Tools = []llm.ToolDefinition{
						{Name: "ping", Parameters: json.RawMessage(`{"type":"object","$defs":{"tag":{"type":"string","maxLength":4}},"properties":{"tag":{"$ref":"#/$defs/tag"}},"maxProperties":1,"additionalProperties":false}`)},
						{Name: alerts.Name(), Description: alerts.Description(), Parameters: alerts.Parameters()},
						{Name: "heartbeat"},
					}
					requests := 0
					http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
						requests++
						lastMessage := checkBedrockToolSchemas1582(r, model, req.Tools)
						if requests == 2 {
							result := string(lastMessage)
							if model == bedrockClaude1582 {
								Expect(result).To(ContainSubstring(`"tool_use_id":"first"`))
								return bedrockReply(`{"type":"message","role":"assistant","content":[{"type":"text","text":"sunny"}],"stop_reason":"end_turn"}`), nil
							}
							Expect(result).To(ContainSubstring(`"tool_call_id":"first"`))
							return bedrockReply(bedrockChatReply), nil
						}
						if model == bedrockClaude1582 {
							if stream {
								return claudeToolStream1582("complete"), nil
							}
							return bedrockReply(`{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"first","name":"ping","input":{}}],"stop_reason":"tool_use"}`), nil
						}
						if stream {
							events := chatStart1582 + "data: " + first1582 + last1582 + "\n\n" + usage1582
							if model == bedrockRuntime1582 {
								events += done1582
							}
							resp := bedrockReply(events)
							resp.Header.Set("Content-Type", "text/event-stream")
							return resp, nil
						}
						return bedrockReply(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"first","type":"function","function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), nil
					})
					client := bedrockTestClient1582(ctx, model)
					var first llm.ChatResponse
					var err error
					if stream {
						first, err = client.StreamChat(ctx, req, func(llm.ChatStreamEvent) error { return nil })
					} else {
						first, err = client.Chat(ctx, req)
					}
					Expect(err).NotTo(HaveOccurred())
					Expect(first.ToolCalls).To(HaveLen(1))
					req.Messages = append(req.Messages, first.Message, llm.Message{Role: "tool", ToolName: "ping", ToolCallID: first.ToolCalls[0].ID, Content: "sunny"})
					final, err := client.Chat(ctx, req)
					Expect(err).NotTo(HaveOccurred())
					Expect(final.Message.Content).To(Equal("sunny"))
					Expect(requests).To(Equal(2))
				}, Entry("regular", false), Entry("streaming", true),
			)
		})
	}

	DescribeTable("IT-KA-1582-004, IT-KA-1582-008, UT-KA-1582-005 preserves text and checks the stream boundary",
		func(ctx SpecContext, model, trailer string, valid bool) {
			cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockAuth: apiKey, bedrockRegion: us-east-1}\n", model))
			Expect(err).NotTo(HaveOccurred())
			cfg.AI.LLM.APIKey = bedrockKey1582
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				var body struct {
					Stream  bool `json:"stream"`
					Options struct {
						Usage bool `json:"include_usage"`
					} `json:"stream_options"`
				}
				Expect(json.NewDecoder(r.Body).Decode(&body)).To(Succeed())
				Expect(body.Stream && body.Options.Usage).To(BeTrue())
				response := bedrockReply(text1582 + trailer)
				response.Header.Set("Content-Type", "text/event-stream")
				return response, nil
			})
			client, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(client.Close)
			var deltas strings.Builder
			done := 0
			res, err := client.StreamChat(ctx, helloChatRequest(), func(e llm.ChatStreamEvent) error {
				deltas.WriteString(e.Delta)
				if e.Done {
					done++
				}
				return nil
			})
			if !valid {
				Expect(err).To(HaveOccurred())
				Expect(done).To(BeZero())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(done).To(Equal(1))
			Expect(deltas.String()).To(Equal("sunny"))
			Expect(res.Message.Content).To(Equal(deltas.String()))
			Expect(res.Usage.TotalTokens).To(Equal(11))
			Expect(res.FinishReason).To(Equal(llm.FinishReasonStop))
		},
		Entry("Runtime with [DONE]", bedrockRuntime1582, finish1582+usage1582+done1582, true),
		Entry("Mantle without [DONE]", bedrockMantle1582, finish1582+usage1582, true),
		Entry("Runtime omits choices", bedrockRuntime1582, finish1582+strings.Replace(usage1582, `"choices":[],`, "", 1)+done1582, true),
		Entry("Mantle omits choices", bedrockMantle1582, finish1582+strings.Replace(usage1582, `"choices":[],`, "", 1), true),
		Entry("Runtime compact usage", bedrockRuntime1582, finish1582+strings.Replace(usage1582, `data: {"choices":[],`, "data:{", 1)+done1582, true),
		Entry("Mantle compact usage", bedrockMantle1582, finish1582+strings.Replace(usage1582, `data: {"choices":[],`, "data:{", 1), true),
		Entry("Mantle missing usage and terminator", bedrockMantle1582, finish1582, false),
		Entry("Mantle missing model finish", bedrockMantle1582, usage1582, false),
		Entry("Runtime missing terminator", bedrockRuntime1582, finish1582+usage1582, false),
		Entry("Runtime missing model finish", bedrockRuntime1582, done1582, false),
	)

	It("UT-KA-1582-006 keeps parameterless tools local to their offered turn", func() {
		tools, err := llm.ResolveBedrockTools([]llm.ToolDefinition{{Name: "ping"}})
		Expect(err).NotTo(HaveOccurred())
		reply := llm.ChatResponse{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls:    []llm.ToolCall{{ID: "first", Name: "ping", Arguments: "{}"}},
		}
		_, err = llm.CheckToolTurn(reply, tools)
		Expect(err).NotTo(HaveOccurred())
		empty, err := llm.ResolveBedrockTools(nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = llm.CheckToolTurn(reply, empty)
		Expect(err).To(MatchError(ContainSubstring("not offered")))
	})

	DescribeTable("UT-KA-1582-006 validates original numbers before returning either sibling",
		func(arguments string, valid bool) {
			tools, err := llm.ResolveBedrockTools([]llm.ToolDefinition{
				{Name: "ping"},
				{Name: "logs", Parameters: json.RawMessage(`{"type":"object","properties":{"tailLines":{"type":"integer"}}}`)},
			})
			Expect(err).NotTo(HaveOccurred())
			reply := llm.ChatResponse{FinishReason: llm.FinishReasonToolCalls, ToolCalls: []llm.ToolCall{
				{ID: "first", Name: "ping", Arguments: "{}"},
				{ID: "second", Name: "logs", Arguments: arguments},
			}}
			result, err := llm.CheckToolTurn(reply, tools)
			if valid {
				Expect(err).NotTo(HaveOccurred())
				Expect(result.ToolCalls).To(Equal(reply.ToolCalls))
				return
			}
			Expect(err).To(HaveOccurred())
			Expect(llm.IsRetryable(err)).To(BeFalse())
			Expect(result.ToolCalls).To(BeEmpty())
		},
		Entry("integer", `{"tailLines":1}`, true),
		Entry("fraction rounded by float64", `{"tailLines":1.00000000000000001}`, false),
		Entry("second object", `{"tailLines":1} {}`, false),
		Entry("trailing garbage", `{"tailLines":1} !`, false),
	)

	DescribeTable("UT-KA-1582-009 distinguishes terminal refusals from malformed tool turns",
		func(reason string) {
			reply := llm.ChatResponse{
				Message:      llm.Message{Role: "assistant", Content: "Request declined"},
				FinishReason: reason,
				Usage:        llm.TokenUsage{TotalTokens: 12},
			}
			result, err := llm.CheckToolTurn(reply, nil)
			Expect(err).To(MatchError(ContainSubstring(reason)))
			Expect(err.Error()).NotTo(ContainSubstring("tool"))
			Expect(llm.IsRetryable(err)).To(BeFalse())
			Expect(result.ToolCalls).To(BeEmpty())
			reply.ToolCalls = []llm.ToolCall{{ID: "unsafe", Name: "lookup", Arguments: "{}"}}
			result, err = llm.CheckToolTurn(reply, llm.BedrockToolSchemas{"lookup": nil})
			Expect(err).To(HaveOccurred())
			Expect(llm.IsRetryable(err)).To(BeFalse())
			Expect(result.ToolCalls).To(BeEmpty())
		},
		Entry("filtered", "content_filter"), Entry("declined", "refusal"), Entry("guardrail", "guardrail_interrupted"),
	)

	DescribeTable("IT-KA-1582-009 omits raw Bedrock HTTP errors from agent diagnostics",
		func(ctx SpecContext, model, auth string) {
			cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockAuth: %q, bedrockRegion: us-east-1}\n", model, auth))
			Expect(err).NotTo(HaveOccurred())
			if auth == pkgconfig.BedrockAuthAPIKey {
				cfg.AI.LLM.APIKey = bedrockKey1582
			}
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				resp := bedrockReply(`{"type":"error","error":{"type":"invalid_request_error","message":"fixture-private-value"}}`)
				resp.Request = r
				resp.StatusCode = http.StatusBadRequest
				return resp, nil
			})
			client, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(client.Close)
			_, err = client.Chat(ctx, helloChatRequest())
			Expect(err).To(HaveOccurred())
			Expect(llm.IsRetryable(err)).To(BeFalse())
			Expect(err.Error()).To(ContainSubstring("400"))
			Expect(err.Error()).NotTo(ContainSubstring("fixture-private-value"))
		}, Entry("Claude", bedrockClaude1582, pkgconfig.BedrockAuthPodIdentity), Entry("Chat", bedrockRuntime1582, pkgconfig.BedrockAuthAPIKey),
	)

	DescribeTable("IT-KA-1582-009 classifies Bedrock stream failures before retry",
		func(ctx SpecContext, model, payload, diagnostic string, attempts int) {
			requests := 0
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				requests++
				if model == bedrockClaude1582 {
					Expect(r.URL.Path).To(Equal("/model/" + model + "/invoke-with-response-stream"))
					resp := claudeToolStream1582(payload)
					resp.Request = r
					return resp, nil
				}
				Expect(r.URL.Path).To(HaveSuffix("/chat/completions"))
				resp := bedrockReply(payload)
				resp.Header.Set("Content-Type", "text/event-stream")
				return resp, nil
			})
			client := bedrockTestClient1582(ctx, model)
			req := helloChatRequest()
			req.Tools = []llm.ToolDefinition{{Name: "ping", Parameters: json.RawMessage(`{"type":"object"}`)}}
			done := 0
			_, err := llm.RetryWithBackoff(ctx, 2, backoff.Config{}, func(int) llm.AttemptResult[llm.ChatResponse] {
				resp, streamErr := client.StreamChat(ctx, req, func(evt llm.ChatStreamEvent) error {
					if evt.Done {
						done++
					}
					return nil
				})
				Expect(resp.ToolCalls).To(BeEmpty())
				Expect(llm.IsRetryable(streamErr)).To(Equal(attempts > 1))
				return llm.AttemptResult[llm.ChatResponse]{Value: resp, Err: streamErr, SafeToRetry: llm.IsRetryable(streamErr)}
			})
			Expect(err).To(HaveOccurred())
			Expect(done).To(BeZero())
			Expect(requests).To(Equal(attempts))
			Expect(err.Error()).To(ContainSubstring(diagnostic))
			Expect(err.Error()).NotTo(ContainSubstring("fixture-private-value"))
		},
		Entry("Claude refusal", bedrockClaude1582, "refusal", "refusal", 1),
		Entry("Chat filtered", bedrockRuntime1582, chatStart1582+strings.Replace(finish1582, `"stop"`, `"content_filter"`, 1)+done1582, "content_filter", 1),
		Entry("Chat guardrail", bedrockMantle1582, chatStart1582+strings.Replace(finish1582, `"stop"`, `"guardrail_interrupted"`, 1)+usage1582, "guardrail_interrupted", 1),
		Entry("Claude missing stop", bedrockClaude1582, "missing stop", "message_stop", 1),
		Entry("Claude validation exception", bedrockClaude1582, "exception:validationException", "validationException", 1),
		Entry("Claude throttling", bedrockClaude1582, "exception:throttlingException", "provider stream error", 2),
		Entry("Claude model stream error", bedrockClaude1582, "exception:modelStreamErrorException", "provider stream error", 2),
		Entry("Claude unknown exception", bedrockClaude1582, "exception:fixture-private-value", "provider stream error", 2),
		Entry("Claude invalid request", bedrockClaude1582, "error:invalid_request_error", "invalid_request_error", 1),
		Entry("Claude authentication", bedrockClaude1582, "error:authentication_error", "authentication_error", 1),
		Entry("Claude permission", bedrockClaude1582, "error:permission_error", "permission_error", 1),
		Entry("Claude missing resource", bedrockClaude1582, "error:not_found_error", "not_found_error", 1),
		Entry("Claude billing error", bedrockClaude1582, "error:billing_error", "billing_error", 1),
		Entry("Claude timeout", bedrockClaude1582, "error:timeout_error", "provider stream error", 2),
		Entry("Claude rate limit", bedrockClaude1582, "error:rate_limit_error", "provider stream error", 2),
		Entry("Claude service error", bedrockClaude1582, "error:api_error", "provider stream error", 2),
		Entry("Claude overloaded", bedrockClaude1582, "error:overloaded_error", "provider stream error", 2),
		Entry("Claude unknown event", bedrockClaude1582, "unknown event", "event order", 1),
		Entry("Claude open tool", bedrockClaude1582, "open block", "event order", 1),
		Entry("Chat missing finish", bedrockRuntime1582, chatStart1582+done1582, "finish", 1),
		Entry("Chat missing terminator", bedrockRuntime1582, chatStart1582+finish1582, "[DONE]", 1),
		Entry("Chat malformed chunk", bedrockRuntime1582, "data: {\n\n", "decode", 1),
		Entry("Chat invalid index", bedrockMantle1582, chatStart1582+"data: "+strings.Replace(first1582, `"index":0`, `"index":-1`, 1), "tool index", 1),
		Entry("Chat provider validation", bedrockRuntime1582, "data: "+`{"error":{"type":"invalid_request_error","message":"fixture-private-value"}}`+"\n\n", "invalid_request_error", 1),
		Entry("Chat compact error after pending tools", bedrockRuntime1582, chatStart1582+"data: "+first1582+last1582+"\n\ndata:"+`{"error":{"type":"invalid_request_error","message":"fixture-private-value"}}`+"\n\n"+done1582, "invalid_request_error", 1),
		Entry("Chat provider throttling", bedrockMantle1582, "data: "+`{"error":{"code":"ThrottlingException","message":"fixture-private-value"}}`+"\n\n", "ThrottlingException", 2),
		Entry("Chat unknown error", bedrockMantle1582, "data: "+`{"error":{"type":"fixture-private-value","code":"fixture-private-value"}}`+"\n\n", "provider error", 2),
	)

	It("IT-KA-1582-010 rejects an unusable phase budget before swapping clients", func(ctx SpecContext) {
		cfg, err := kaconfig.Load([]byte("ai:\n  llm: {provider: bedrock, bedrockRegion: us-east-1, bedrockAuth: podIdentity}\n"))
		Expect(err).NotTo(HaveOccurred())
		doc := fmt.Sprintf("model: %q\n", bedrockClaude1582)
		rt, err := kaconfig.LoadLLMRuntime([]byte(doc))
		Expect(err).NotTo(HaveOccurred())
		http.DefaultTransport = bedrockPeer(func(*http.Request) (*http.Response, error) {
			return bedrockReply(`{"id":"msg_reply","role":"assistant","type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`), nil
		})
		client, _ := buildLLMClients(cfg, rt, logr.Discard())
		DeferCleanup(client.Close)
		before := client.Snapshot()
		reload := llmRuntimeReloadCallback(cfg, client, logr.Discard(), nil, rt)
		override := fmt.Sprintf("phaseModels:\n  rca: {provider: bedrock, model: %q, bedrockRegion: us-east-1, bedrockAuth: podIdentity, reasoning: {enabled: true, budgetTokens: 21333}}\n", bedrockClaude1582)
		Expect(reload(doc + override)).To(MatchError(ContainSubstring("budgetTokens")))
		Expect(client.Snapshot()).To(BeIdenticalTo(before))
		reply, err := client.Chat(ctx, helloChatRequest())
		Expect(err).NotTo(HaveOccurred())
		Expect(reply.Message.Content).To(Equal("ok"))
	})

	It("IT-KA-1582-011 requires key resolution before constructing a Chat client", func(ctx SpecContext) {
		cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockAuth: apiKey, bedrockRegion: us-east-1}\n", bedrockRuntime1582))
		Expect(err).NotTo(HaveOccurred())
		cfg.AI.LLM.APIKeyFile = writeProfileKey2515("selected")
		_, err = buildLLMClientFromConfig(ctx, cfg.AI.LLM)
		Expect(err).To(MatchError(ContainSubstring("resolved API key")))
		resolved, err := kaconfig.ResolveEffectiveLLM(cfg.AI.LLM, kaconfig.LLMRuntimeConfig{}, nil, "ai.llm")
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.APIKey).To(Equal(bedrockKey1582))
		client, err := buildLLMClientFromConfig(ctx, resolved)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(client.Close)
	})

	DescribeTable("IT-KA-1582-003 uses each regional Chat route and never follows redirects",
		func(ctx SpecContext, model, endpoint string) {
			cfg, err := kaconfig.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockRegion: us-east-1, bedrockAuth: apiKey}\n", model))
			Expect(err).NotTo(HaveOccurred())
			cfg.AI.LLM.APIKey = bedrockKey1582
			GinkgoT().Setenv("AWS_BEARER_TOKEN_BEDROCK", "unused")
			redirect := false
			http.DefaultTransport = bedrockPeer(func(r *http.Request) (*http.Response, error) {
				Expect(r.URL.String()).To(Equal(endpoint))
				Expect(r.Header.Get("Authorization")).To(Equal("Bearer " + bedrockKey1582))
				Expect(r.Header.Get("X-Amz-Security-Token")).To(BeEmpty())
				var body struct {
					Model string `json:"model"`
				}
				Expect(json.NewDecoder(r.Body).Decode(&body)).To(Succeed())
				Expect(body.Model).To(Equal(model))
				if redirect {
					return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"https://other.invalid"}}, Body: http.NoBody}, nil
				}
				return bedrockReply(bedrockChatReply), nil
			})
			client, err := buildLLMClientFromConfig(ctx, cfg.AI.LLM)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(client.Close)
			res, err := client.Chat(ctx, helloChatRequest())
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Message.Content).To(Equal("sunny"))
			Expect(res.Usage.TotalTokens).To(Equal(11))
			redirect = true
			_, err = client.Chat(ctx, helloChatRequest())
			Expect(err).To(HaveOccurred())
		},
		Entry("Runtime", bedrockRuntime1582, "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1/chat/completions"),
		Entry("Mantle", bedrockMantle1582, "https://bedrock-mantle.us-east-1.api.aws/v1/chat/completions"),
	)
})
