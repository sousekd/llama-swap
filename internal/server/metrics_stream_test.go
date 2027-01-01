package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server/exchange"
	"github.com/mostlygeek/llama-swap/internal/server/usage"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const observedChatOutput = `data: {"object":"chat.completion.chunk","choices":[{"delta":{"content":"hello"}}]}` + "\n"
const observedChatUsage = `data: {"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}`

func TestServer_ChatStreamFallback_Rates(t *testing.T) {
	tests := []struct {
		name       string
		extra      string
		wantPrompt float64
		wantOutput float64
	}{
		{"missing rates", "", -1, 8},
		{"reported rates", `,"prompt_tokens_per_second":35,"generation_tokens_per_second":17`, 35, 17},
		{"reported zero", `,"prompt_tokens_per_second":0,"generation_tokens_per_second":0`, 0, 0},
		{"missing decode", `,"prompt_tokens_per_second":35`, 35, 8},
		{"missing prompt", `,"generation_tokens_per_second":17`, -1, 17},
		{"null rates", `,"prompt_tokens_per_second":null,"generation_tokens_per_second":null`, -1, 8},
		{"non-numeric rates", `,"prompt_tokens_per_second":"unknown","generation_tokens_per_second":false`, -1, 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			final := strings.Replace(observedChatUsage, `"prompt_tokens":10`, `"prompt_tokens":10`+tt.extra, 1)
			body := observedChatOutput + observedChatOutput + final + "\n"
			u, err := usage.Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", []byte(body), time.Now())
			require.NoError(t, err)
			before := u
			o := newChatStreamObserver("/v1/chat/completions")
			o.observe([]byte(observedChatOutput), 200*time.Millisecond)
			o.observe([]byte(observedChatOutput+final+"\n"), 700*time.Millisecond)
			o.applyRateFallback(&u.Tokens)
			assert.Equal(t, tt.wantPrompt, u.Tokens.PromptPerSecond)
			assert.Equal(t, tt.wantOutput, u.Tokens.TokensPerSecond)
			before.Tokens.TokensPerSecond = tt.wantOutput
			assert.Equal(t, before, u, "only TokensPerSecond may change")
		})
	}
}

func TestServer_ChatStreamFallback_EngineIndependent(t *testing.T) {
	for _, upstream := range []hint.Upstream{
		hint.Unknown, hint.OpenAICompatible, hint.OpenAI, hint.Anthropic,
		hint.OpenRouter, hint.LlamaSwap, hint.VLLM, hint.LlamaServer,
		hint.OMLX, hint.TabbyAPI, hint.TensorFold, hint.Kyojin,
		hint.Radiance, hint.Halogen, hint.Hipfire, hint.FastFlowLM, hint.Gufo,
	} {
		t.Run(string(upstream), func(t *testing.T) {
			u, err := usage.Extract(upstream, "/v1/chat/completions", "text/event-stream",
				[]byte(observedChatOutput+observedChatUsage+"\n"), time.Now())
			require.NoError(t, err)
			o := newChatStreamObserver("/v1/chat/completions")
			o.observe([]byte(observedChatOutput), 200*time.Millisecond)
			o.observe([]byte(observedChatOutput+observedChatUsage), 700*time.Millisecond)
			o.applyRateFallback(&u.Tokens)
			assert.Equal(t, -1.0, u.Tokens.PromptPerSecond)
			assert.Equal(t, 8.0, u.Tokens.TokensPerSecond)
			assert.Equal(t, 1, u.Tokens.ReasoningTokens)
		})
	}
}

func TestServer_ChatStreamFallback_NativeNormalization(t *testing.T) {
	for _, tt := range []struct {
		name, extra string
		upstream    hint.Upstream
		prompt, gen float64
		input       int
	}{
		{"llama counts and missing decode", `,"timings":{"prompt_n":8,"cache_n":2,"predicted_n":5,"prompt_per_second":80,"draft_n":3,"draft_n_accepted":2}`, hint.LlamaServer, 80, 8, 10},
		{"vllm uses ttft without queue subtraction", `,"metrics":{"time_to_first_token_ms":200,"queue_time_ms":100,"mean_itl_ms":20,"speculative_decoding":{"num_draft_tokens":3,"num_accepted_draft_tokens":2}}`, hint.VLLM, 40, 50, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			final := strings.TrimSuffix(observedChatUsage, "}") + tt.extra + "}\n"
			u, err := usage.Extract(tt.upstream, "/v1/chat/completions", "text/event-stream",
				[]byte(observedChatOutput+final), time.Now())
			require.NoError(t, err)
			o := newChatStreamObserver("/v1/chat/completions")
			o.observe([]byte(observedChatOutput), 200*time.Millisecond)
			o.observe([]byte(observedChatOutput+final), 700*time.Millisecond)
			o.applyRateFallback(&u.Tokens)
			assert.Equal(t, tt.prompt, u.Tokens.PromptPerSecond)
			assert.Equal(t, tt.gen, u.Tokens.TokensPerSecond)
			assert.Equal(t, tt.input, u.Tokens.InputTokens)
			assert.Equal(t, 2, u.Tokens.CachedTokens)
			assert.Equal(t, 3, u.Tokens.DraftTokens)
			assert.Equal(t, 2, u.Tokens.DraftAccTokens)
		})
	}
}

func TestServer_ChatStreamFallback_Eligibility(t *testing.T) {
	for _, tt := range []struct {
		name, final          string
		first, last          time.Duration
		input, output, cache int
		gen                  float64
	}{
		{"normal", observedChatUsage, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, 8},
		{"finish_reason empty delta", `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, 8},
		{"finish_reason with content", `data: {"choices":[{"index":0,"delta":{"content":"!"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, 5},
		{"missing choices field", `data: {"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, 8},
		{"compact data prefix", `data:{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, 8},
		{"missing final", "", 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"intermediate usage", `data: {"object":"chat.completion.chunk","choices":[{"delta":{}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"intermediate usage null finish_reason", `data: {"object":"chat.completion.chunk","choices":[{"delta":{"content":"hi"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"intermediate usage empty finish_reason", `data: {"object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":""}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"error envelope ignored", `data: {"error":{"message":"boom"},"usage":{"completion_tokens":5}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"missing count", `data: {"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":10}}`, 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"invalid count", strings.Replace(observedChatUsage, `"completion_tokens":5`, `"completion_tokens":null`, 1), 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"fractional count", strings.Replace(observedChatUsage, `"completion_tokens":5`, `"completion_tokens":1.5`, 1), 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"batched output", observedChatUsage, 200 * time.Millisecond, 200 * time.Millisecond, 10, 5, 2, -1},
		{"zero first interval", observedChatUsage, 0, 500 * time.Millisecond, 10, 5, 2, 8},
		{"one token", strings.Replace(observedChatUsage, `"completion_tokens":5`, `"completion_tokens":1`, 1), 200 * time.Millisecond, 700 * time.Millisecond, 10, 1, 2, -1},
		{"final zero overrides partial counts", strings.Replace(observedChatUsage, `"completion_tokens":5`, `"completion_tokens":0`, 1), 200 * time.Millisecond, 700 * time.Millisecond, 10, 5, 2, -1},
		{"no output", observedChatUsage, -1, -1, 10, 5, 2, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := newChatStreamObserver("/v1/chat/completions")
			o.firstOutput, o.lastOutput = tt.first, tt.last
			o.observe([]byte(tt.final), time.Second)
			tokens := TokenMetrics{InputTokens: tt.input, OutputTokens: tt.output, CachedTokens: tt.cache, PromptPerSecond: -1, TokensPerSecond: -1}
			o.applyRateFallback(&tokens)
			assert.Equal(t, -1.0, tokens.PromptPerSecond)
			assert.Equal(t, tt.gen, tokens.TokensPerSecond)
		})
	}
}

func TestServer_ChatStreamObserver_OutputAndSplitLines(t *testing.T) {
	for _, delta := range []string{
		`{"content":"text"}`, `{"reasoning_content":"think"}`, `{"reasoning":"think"}`,
		`{"refusal":"cannot help"}`, `{"tool_calls":[{"index":0}]}`, `{"function_call":{"arguments":"{}"}}`,
	} {
		t.Run(delta, func(t *testing.T) {
			o := newChatStreamObserver("/v1/chat/completions")
			o.observe([]byte(": comment\ndata: [DONE]\ndata: invalid\n"+
				`data: {"object":"chat.completion.chunk","choices":[{"delta":{"role":"assistant"}}]}`+"\n"+
				`data: {"choices":[{"delta":{"role":"assistant","content":"","tool_calls":[]}}]}`+"\n"), 100*time.Millisecond)
			// Omit "object" on the output delta to verify servers that leave it out are still observed.
			line := `data: {"choices":[{"delta":{}},{"delta":` + delta + `}]}`
			o.observe([]byte(line[:20]), 150*time.Millisecond)
			o.observe([]byte(line[20:]+"\n"), 200*time.Millisecond)
			o.observe([]byte(observedChatOutput+observedChatOutput), 700*time.Millisecond)
			assert.Equal(t, 200*time.Millisecond, o.firstOutput)
			assert.Equal(t, 700*time.Millisecond, o.lastOutput)
		})
	}
}

func TestServer_ChatStreamObserver_ResetExcludesLoadingState(t *testing.T) {
	ex := exchange.Wrap(httptest.NewRecorder())
	chat := newChatStreamObserver("/v1/chat/completions")
	resp := newResponseObserver(ex, "/v1/chat/completions", &hint.Request{}, false)
	resp.chat = chat
	ex.Attach(resp)
	ex.Header().Set("Content-Type", "text/event-stream")
	ex.WriteHeader(http.StatusOK)

	// Synthetic loading frames carry object:"chat.completion.chunk" since #1417.
	loadingChunk := `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"llama-swap loading model: m"},"finish_reason":null}]}` + "\n\n"
	chat.observe([]byte(loadingChunk), 50*time.Millisecond)
	assert.Equal(t, 50*time.Millisecond, chat.firstOutput)

	// The router resets the observer once loading finishes and before the real
	// upstream starts writing.
	swaputil.ResetStreamObserver(ex)
	assert.Equal(t, time.Duration(-1), chat.firstOutput)
	assert.Equal(t, time.Duration(-1), chat.lastOutput)

	chat.observe([]byte(observedChatOutput), 5*time.Second)
	chat.observe([]byte(observedChatOutput+observedChatUsage+"\n"), 5500*time.Millisecond)
	tokens := TokenMetrics{InputTokens: 10, OutputTokens: 5, PromptPerSecond: -1, TokensPerSecond: -1}
	chat.applyRateFallback(&tokens)
	assert.Equal(t, 8.0, tokens.TokensPerSecond)
}

func TestServer_ChatStreamFallback_Middleware(t *testing.T) {
	for _, tt := range []struct {
		name, path                         string
		stream, compressed, captures, peer bool
		status                             int
		estimate                           bool
	}{
		{"chat", "/v1/chat/completions", true, false, false, false, 200, true},
		{"versionless", "/v/chat/completions", true, false, false, false, 200, true},
		{"direct upstream", "/upstream/m/v1/chat/completions", true, false, false, false, 200, true},
		{"peer and capture", "/v1/chat/completions", true, false, true, true, 200, true},
		{"responses", "/v1/responses", true, false, false, false, 200, false},
		{"messages", "/v1/messages", true, false, false, false, 200, false},
		{"json", "/v1/chat/completions", false, false, false, false, 200, false},
		{"compressed", "/v1/chat/completions", true, true, false, false, 200, false},
		{"error", "/v1/chat/completions", true, false, false, false, 500, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			captureMB := 0
			if tt.captures {
				captureMB = 1
			}
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, captureMB)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			handler := CreateMetricsMiddleware(mm, cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h := hint.From(r.Context())
				h.Route, h.Upstream = hint.RouteLocal, hint.Unknown
				if tt.peer {
					h.Route, h.PeerID, h.Upstream = hint.RoutePeer, "test-peer", hint.OpenAI
				}
				contentType := "application/json"
				body := `{"usage":{"prompt_tokens":10,"completion_tokens":5}}`
				if tt.stream {
					contentType, body = "text/event-stream", observedChatOutput+observedChatUsage+"\n"
				}
				w.Header().Set("Content-Type", contentType)
				if tt.compressed {
					var buf bytes.Buffer
					zw := gzip.NewWriter(&buf)
					_, err := zw.Write([]byte(body))
					require.NoError(t, err)
					require.NoError(t, zw.Close())
					body = buf.String()
					w.Header().Set("Content-Encoding", "gzip")
				}
				w.WriteHeader(tt.status)
				if tt.estimate {
					_, err := io.WriteString(w, observedChatOutput)
					require.NoError(t, err)
					time.Sleep(500 * time.Millisecond)
					_, err = io.WriteString(w, observedChatOutput+observedChatUsage+"\n")
					require.NoError(t, err)
					return
				}
				_, err := io.WriteString(w, body)
				require.NoError(t, err)
			}))
			r := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(`{"model":"m"}`))
			r.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(httptest.NewRecorder(), r)
			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			tokens := entries[0].Tokens
			if tt.estimate {
				assert.Equal(t, -1.0, tokens.PromptPerSecond)
				assert.InDelta(t, 8.0, tokens.TokensPerSecond, 2.5)
			} else {
				assert.LessOrEqual(t, tokens.PromptPerSecond, 0.0)
				assert.NotEqual(t, 8.0, tokens.TokensPerSecond)
			}
			assert.Equal(t, tt.captures, entries[0].HasCapture)
			if tt.peer {
				assert.Equal(t, "peer", entries[0].Route)
				assert.Equal(t, "test-peer", entries[0].PeerID)
			}
		})
	}
}

type chatStreamPartialWriter struct {
	header http.Header
	n      int
	err    error
}

func (w *chatStreamPartialWriter) Header() http.Header       { return w.header }
func (w *chatStreamPartialWriter) WriteHeader(int)           {}
func (w *chatStreamPartialWriter) Write([]byte) (int, error) { return w.n, w.err }

func TestServer_ChatStreamObserver_ResponseWrites(t *testing.T) {
	for _, tt := range []struct {
		name, contentType, encoding string
		writer                      http.ResponseWriter
		observe                     bool
		failed                      bool
	}{
		{"SSE", "text/event-stream; charset=utf-8", "", httptest.NewRecorder(), true, false},
		{"SSE uppercase", "TEXT/EVENT-STREAM; charset=UTF-8", "", httptest.NewRecorder(), true, false},
		{"SSE identity", "text/event-stream", "identity", httptest.NewRecorder(), true, false},
		{"SSE prefix mismatch", "text/event-stream-custom", "", httptest.NewRecorder(), false, false},
		{"JSON", "application/json", "", httptest.NewRecorder(), false, false},
		{"gzip", "text/event-stream", "gzip", httptest.NewRecorder(), false, false},
		{"short write", "text/event-stream", "", &chatStreamPartialWriter{header: make(http.Header), n: 1}, false, true},
		{"write error", "text/event-stream", "", &chatStreamPartialWriter{header: make(http.Header), err: io.ErrClosedPipe}, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.writer.Header().Set("Content-Type", tt.contentType)
			tt.writer.Header().Set("Content-Encoding", tt.encoding)
			ex := exchange.Wrap(tt.writer)
			chat := newChatStreamObserver("/v1/chat/completions")
			chat.start = time.Now().Add(-time.Second)
			resp := newResponseObserver(ex, "/v1/chat/completions", &hint.Request{}, false)
			resp.chat = chat
			ex.Attach(resp)
			ex.Write([]byte(observedChatOutput))
			assert.Equal(t, tt.failed, chat.failed)
			if tt.observe {
				assert.GreaterOrEqual(t, chat.firstOutput, time.Second)
			} else {
				assert.Equal(t, time.Duration(-1), chat.firstOutput)
			}
		})
	}
}

func TestServer_ChatStreamObserver_HeaderGates(t *testing.T) {
	for _, tt := range []struct {
		name, contentType, encoding string
		status                      int
		observe                     bool
	}{
		{"ok SSE", "text/event-stream", "", http.StatusOK, true},
		{"switching protocols", "text/event-stream", "", http.StatusSwitchingProtocols, false},
		{"server error", "text/event-stream", "", http.StatusInternalServerError, false},
		{"compressed", "text/event-stream", "gzip", http.StatusOK, false},
		{"identity", "text/event-stream", "identity", http.StatusOK, true},
		{"JSON", "application/json", "", http.StatusOK, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chat := newChatStreamObserver("/v1/chat/completions")
			h := http.Header{}
			h.Set("Content-Type", tt.contentType)
			h.Set("Content-Encoding", tt.encoding)
			chat.Header(tt.status, h)
			chat.WriteStart([]byte(observedChatOutput))
			chat.Data([]byte(observedChatOutput))
			if tt.observe {
				assert.GreaterOrEqual(t, chat.firstOutput, time.Duration(0))
			} else {
				assert.Equal(t, time.Duration(-1), chat.firstOutput)
			}
		})
	}
}
