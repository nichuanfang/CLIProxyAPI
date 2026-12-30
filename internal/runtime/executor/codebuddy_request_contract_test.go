package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodeBuddyChatAlwaysRequestsUpstreamStream(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, explicitFalse := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/explicit-false=%t", streaming, explicitFalse), func(t *testing.T) {
				bodies := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Error(errRead)
						return
					}
					bodies <- body
					if !ojson.GetBytes(body, "stream").Bool() {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"code":11101,"msg":"Non-stream chat request is currently not supported"}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer server.Close()
				doc := ojson.NewDocString(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hello"}]}`)
				if explicitFalse {
					_ = doc.Set("stream", false)
				}
				auth := &coreauth.Auth{Attributes: map[string]string{"base_url": server.URL}, Metadata: map[string]any{"access_token": "test-token"}}
				req := core.Request{Model: "deepseek-v4.1-flash", Payload: doc.Bytes()}
				opts := core.Options{SourceFormat: translator.FormatOpenAI, OriginalRequest: req.Payload, Stream: streaming}
				exec := NewCodeBuddyExecutor(&config.Config{})
				if streaming {
					result, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
					if errStream != nil {
						t.Fatal(errStream)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				} else if _, errExecute := exec.Execute(context.Background(), auth, req, opts); errExecute != nil {
					t.Fatal(errExecute)
				}
				if body := <-bodies; !ojson.GetBytes(body, "stream_options.include_usage").Bool() {
					t.Fatalf("missing usage request: %s", body)
				}
			})
		}
	}
}

func TestCodeBuddyUnsupportedToolChoiceDoesNotReachUpstream(t *testing.T) {
	for _, choice := range []string{`{"type":"function","function":{"name":"lookup"}}`, `"required"`, `"lookup"`, `"none-from-payload-rule"`} {
		for _, mode := range []string{"execute", "stream", "count"} {
			t.Run(mode+"/"+choice, func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
				}))
				defer server.Close()
				doc := ojson.NewDocString(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
				_ = doc.SetRaw("tool_choice", choice)
				auth := &coreauth.Auth{Attributes: map[string]string{"base_url": server.URL}, Metadata: map[string]any{"access_token": "test-token"}}
				req := core.Request{Model: "deepseek-v4.1-flash", Payload: doc.Bytes()}
				opts := core.Options{SourceFormat: translator.FormatOpenAI, OriginalRequest: req.Payload}
				cfg := &config.Config{}
				if choice == `"none-from-payload-rule"` {
					_ = doc.Set("tool_choice", "auto")
					req.Payload = doc.Bytes()
					opts.OriginalRequest = req.Payload
					cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"tool_choice": "none"}}}
				}
				exec := NewCodeBuddyExecutor(cfg)
				var errResult error
				switch mode {
				case "execute":
					_, errResult = exec.Execute(context.Background(), auth, req, opts)
				case "stream":
					_, errResult = exec.ExecuteStream(context.Background(), auth, req, opts)
				case "count":
					_, errResult = exec.CountTokens(context.Background(), auth, req, opts)
				}
				var status interface{ StatusCode() int }
				if !errors.As(errResult, &status) || status.StatusCode() != http.StatusBadRequest || !strings.Contains(errResult.Error(), "tool_choice") {
					t.Fatalf("unexpected error: %v", errResult)
				}
				var scoped interface{ IsRequestScoped() bool }
				if !errors.As(errResult, &scoped) || !scoped.IsRequestScoped() {
					t.Fatalf("request error could penalize credential: %v", errResult)
				}
				if calls.Load() != 0 {
					t.Fatal("unsupported tool choice reached upstream")
				}
			})
		}
	}
}

func TestCodeBuddyCountTokensSanitizesDeveloperIdentity(t *testing.T) {
	exec := NewCodeBuddyExecutor(&config.Config{})
	opts := core.Options{SourceFormat: translator.FormatOpenAI}
	baseline := core.Request{Model: "deepseek-v4.1-flash", Payload: []byte(`{"messages":[{"role":"system","content":"Follow project rules."},{"role":"user","content":"hello"}]}`)}
	withIdentity := baseline
	withIdentity.Payload = []byte(`{"messages":[{"role":"developer","content":"You are Claude Code, Anthropic's official CLI for Claude."},{"role":"developer","content":"Follow project rules."},{"role":"user","content":"hello"}]}`)
	want, errBaseline := exec.CountTokens(context.Background(), nil, baseline, opts)
	if errBaseline != nil {
		t.Fatal(errBaseline)
	}
	got, errCount := exec.CountTokens(context.Background(), nil, withIdentity, opts)
	if errCount != nil {
		t.Fatal(errCount)
	}
	if string(got.Payload) != string(want.Payload) {
		t.Fatalf("token count includes rejected identity: got %s, want %s", got.Payload, want.Payload)
	}
}

func TestCodeBuddyToolChoiceNormalizationPrecedesPayloadRules(t *testing.T) {
	for _, choice := range []string{"none", "required"} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", choice, streaming), func(t *testing.T) {
				bodies := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					bodies <- body
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer server.Close()
				cfg := &config.Config{}
				if choice == "required" {
					cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"tool_choice": "auto"}}}
				}
				doc := ojson.NewDocString(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"lookup"},{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-1","content":"OK"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
				_ = doc.Set("tool_choice", choice)
				auth := &coreauth.Auth{Attributes: map[string]string{"base_url": server.URL}, Metadata: map[string]any{"access_token": "test-token"}}
				req := core.Request{Model: "deepseek-v4.1-flash", Payload: doc.Bytes()}
				opts := core.Options{SourceFormat: translator.FormatOpenAI, OriginalRequest: req.Payload, Stream: streaming}
				exec := NewCodeBuddyExecutor(cfg)
				if streaming {
					result, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
					if errStream != nil {
						t.Fatal(errStream)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				} else if _, errExecute := exec.Execute(context.Background(), auth, req, opts); errExecute != nil {
					t.Fatal(errExecute)
				}
				body := <-bodies
				wantMessages := ojson.NewDocString(doc.Get("messages").Raw)
				_ = wantMessages.Set("1.content", " ")
				if ojson.GetBytes(body, "messages").Raw != wantMessages.String() {
					t.Fatalf("tool history changed: %s", body)
				}
				if choice == "none" {
					if ojson.GetBytes(body, "tools").Exists() || ojson.GetBytes(body, "tool_choice").String() != "none" {
						t.Fatalf("disabled tools remain available: %s", body)
					}
				} else if !ojson.GetBytes(body, "tools").Exists() || ojson.GetBytes(body, "tool_choice").String() != "auto" {
					t.Fatalf("operator override was not final: %s", body)
				}
			})
		}
	}
}
