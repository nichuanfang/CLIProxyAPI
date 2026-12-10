package executor

import (
	"context"
	"fmt"
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codeBuddyCompactionSummaryContextKey struct{}

func withCodeBuddyCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codeBuddyCompactionSummaryContextKey{}, true)
}

func codeBuddyCompactionSummaryFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	flag, ok := ctx.Value(codeBuddyCompactionSummaryContextKey{}).(bool)
	return ok && flag
}

// finalizeCodeBuddyCompactionSummaryBodyDoc disables tools for the summary turn.
// Subsequent tool-choice normalization removes definitions but retains history.
func finalizeCodeBuddyCompactionSummaryBodyDoc(doc *ojson.Doc) bool {
	tools := doc.Get("tools")
	if tools.IsArray() && len(tools.Array()) > 0 {
		return doc.Set("tool_choice", "none") == nil
	}
	return false
}

// codeBuddyCompactionRequested reports whether the request is a Codex
// responses/compact call or carries an inline compaction trigger.
func codeBuddyCompactionRequested(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return opts.Alt == "responses/compact" ||
		helps.HasResponsesCompactionTrigger(req.Payload) ||
		helps.HasResponsesCompactionTrigger(opts.OriginalRequest)
}

// codeBuddyCompactionSourcePayload picks the payload that carries the trigger.
func codeBuddyCompactionSourcePayload(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) []byte {
	payload := req.Payload
	if !helps.HasResponsesCompactionTrigger(payload) && helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		payload = opts.OriginalRequest
	}
	if len(payload) == 0 && len(opts.OriginalRequest) > 0 {
		payload = opts.OriginalRequest
	}
	return payload
}

// executeCodeBuddyCompaction performs proxy-side conversation compaction for
// CodeBuddy: the upstream has no compact endpoint, so the summary is produced
// by an ordinary streaming chat completion against the same model and sealed
// into the shared CPA compaction capsule format.
func (e *CodeBuddyExecutor) executeCodeBuddyCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryPayload := prepareClaudeCompactionSummaryPayload(codeBuddyCompactionSourcePayload(req, opts), baseModel)
	summaryDoc := ojson.NewDoc(summaryPayload)
	_ = summaryDoc.Delete("stream")
	summaryPayload = summaryDoc.Bytes()
	// The Responses->Chat translator treats the original request as authoritative
	// for update-intent normalization; both payload and original must carry the
	// summary request or the raw compaction payload is forwarded verbatim.
	summaryReq := cliproxyexecutor.Request{
		Model:    req.Model,
		Payload:  summaryPayload,
		Metadata: req.Metadata,
	}
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = summaryPayload
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse

	summaryResp, errSummary := e.Execute(withCodeBuddyCompactionSummary(ctx), auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	respPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummary(baseModel, summaryResp.Payload)
	if errBuild != nil {
		return resp, fmt.Errorf("build codebuddy compaction response: %w", errBuild)
	}
	return cliproxyexecutor.Response{
		Payload: respPayload,
		Headers: summaryResp.Headers,
	}, nil
}

// executeCodeBuddyCompactionStream serves streaming compaction requests by
// wrapping the non-stream result into the standard Responses SSE event chain.
func (e *CodeBuddyExecutor) executeCodeBuddyCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeCodeBuddyCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, errSummary
	}
	chunks, errBuild := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errBuild != nil {
		return nil, fmt.Errorf("build codebuddy compaction stream: %w", errBuild)
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := summaryResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}
