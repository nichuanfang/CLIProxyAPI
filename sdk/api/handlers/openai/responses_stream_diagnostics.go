package openai

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	responsesDiagnosticItems      = 256
	responsesDiagnosticTools      = 1024
	responsesDiagnosticWarnings   = 4
	responsesDiagnosticLabelLimit = 160
)

// These observers bracket handler normalization, not the upstream wire protocol.
// They never retain content, arguments, schemas, headers, or the request payload.
type responsesStreamDiagnostics struct {
	executor   *responsesStreamObserver
	downstream *responsesStreamObserver
}

type responsesDiagnosticCatalog struct {
	names  map[string]struct{}
	local  map[string]int
	sample []string
	known  bool
}

type responsesDiagnosticItem struct {
	kind string
	done bool
}

type responsesDiagnosticEvent struct {
	kind     string
	item     string
	index    int64
	sequence int64
	count    int
}

type responsesStreamObserver struct {
	logger          *log.Entry
	catalog         *responsesDiagnosticCatalog
	items           map[string]responsesDiagnosticItem
	indexes         map[int64]string
	trace           [8]responsesDiagnosticEvent
	traceNext       int
	traceCount      int
	responseID      string
	cycles          int
	terminal        bool
	trackingLimited bool
	lastItem        string
	lastItemType    string
	warnings        int
	warned          map[string]struct{}
}

func (h *OpenAIResponsesAPIHandler) newResponsesStreamDiagnostics(c *gin.Context, request []byte, transport string) *responsesStreamDiagnostics {
	if !isCodexResponsesClientRequest(c, h.codexExtraUserAgents()...) {
		return nil
	}
	logger := util.LogWithRequestID(c.Request.Context())
	return newResponsesStreamDiagnostics(logger, request, transport)
}

func newResponsesStreamDiagnostics(logger *log.Entry, request []byte, transport string) *responsesStreamDiagnostics {
	catalog := newResponsesDiagnosticCatalog(request)
	model := responsesDiagnosticLabel(ojson.GetBytesNoCopy(request, "model").String())
	observer := func(stage string) *responsesStreamObserver {
		return &responsesStreamObserver{
			logger:  logger.WithFields(log.Fields{"transport": transport, "stream_stage": stage, "model": model}),
			catalog: catalog,
		}
	}
	return &responsesStreamDiagnostics{executor: observer("executor"), downstream: observer("downstream")}
}

func newResponsesDiagnosticCatalog(request []byte) *responsesDiagnosticCatalog {
	catalog := &responsesDiagnosticCatalog{names: make(map[string]struct{}), local: make(map[string]int), known: ojson.ValidBytes(request)}
	var walk func(ojson.Result, string, int)
	walk = func(tools ojson.Result, namespace string, depth int) {
		if depth > 8 {
			catalog.known = false
			return
		}
		tools.ForEach(func(_, tool ojson.Result) bool {
			kind := tool.Get("type").String()
			name := tool.Get("name").String()
			if kind == "namespace" {
				if namespace != "" {
					name = namespace + "." + name
				}
				walk(tool.Get("tools"), name, depth+1)
				return true
			}
			if kind != "function" && kind != "custom" {
				return true
			}
			if name == "" {
				name = tool.Get("function.name").String()
			}
			if name == "" {
				return true
			}
			qualified := name
			if namespace != "" {
				qualified = namespace + "." + name
			}
			if len(qualified) > responsesDiagnosticLabelLimit || len(catalog.names) >= responsesDiagnosticTools {
				catalog.known = false
				return false
			}
			if _, exists := catalog.names[qualified]; !exists {
				catalog.names[strings.Clone(qualified)] = struct{}{}
				catalog.local[strings.Clone(name)]++
			}
			return true
		})
	}
	walk(ojson.GetBytesNoCopy(request, "tools"), "", 0)
	names := make([]string, 0, len(catalog.names))
	for name := range catalog.names {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if len(catalog.sample) == 8 {
			break
		}
		catalog.sample = append(catalog.sample, responsesDiagnosticLabel(name))
	}
	return catalog
}

func responsesDiagnosticLabel(value string) string {
	if len(value) > responsesDiagnosticLabelLimit {
		value = value[:responsesDiagnosticLabelLimit]
	}
	return strings.Clone(strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, sanitizeResponsesStreamEventName(value)))
}

func (d *responsesStreamDiagnostics) observe(stage string, payload []byte, event string) {
	if d == nil || len(payload) == 0 {
		return
	}
	observer := d.downstream
	if stage == "executor" {
		observer = d.executor
	}
	observer.observe(payload, event)
}

func (d *responsesStreamDiagnostics) observeSSE(stage string, frame []byte) {
	if d == nil {
		return
	}
	if payload, ok := responsesSSEDataPayload(frame); ok {
		d.observe(stage, payload, responsesSSEEventName(frame))
	}
}

func (d *responsesStreamDiagnostics) observeResponse(stage string, payload []byte) {
	if d == nil {
		return
	}
	observer := d.downstream
	if stage == "executor" {
		observer = d.executor
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	observer.responseID = responsesDiagnosticLabel(root.Get("id").String())
	observer.checkOutput(root.Get("output"))
}

func (o *responsesStreamObserver) observe(payload []byte, event string) {
	root := util.ParseGJSONBytesNoCopy(payload)
	if kind := root.Get("type").String(); kind != "" {
		event = kind
	}
	if event == "response.created" {
		o.items = nil
		o.indexes = nil
		o.traceNext, o.traceCount = 0, 0
		o.responseID = responsesDiagnosticLabel(root.Get("response.id").String())
		o.lastItem, o.lastItemType = "", ""
		o.terminal, o.trackingLimited = false, false
		o.cycles++
	}
	if !strings.HasPrefix(event, "response.") {
		return
	}
	item := root.Get("item")
	id := item.Get("id").String()
	if id == "" {
		id = root.Get("item_id").String()
	}
	index, sequence := int64(-1), int64(-1)
	if value := root.Get("output_index"); value.Type == ojson.Number {
		index = value.Int()
	}
	if value := root.Get("sequence_number"); value.Type == ojson.Number {
		sequence = value.Int()
	}
	o.record(responsesDiagnosticEvent{kind: event, item: id, index: index, sequence: sequence, count: 1})
	key := ""
	if id != "" {
		if len(id) > responsesDiagnosticLabelLimit {
			return
		}
		key = "id:" + id
	} else if index >= 0 {
		key = o.indexes[index]
		if key == "" {
			key = "index:" + strconv.FormatInt(index, 10)
		}
	}
	switch event {
	case "response.output_item.added", "response.output_item.done":
		if event == "response.output_item.done" {
			o.checkTool(item)
		}
		if key == "" || o.trackingLimited {
			return
		}
		if o.items == nil {
			o.items = make(map[string]responsesDiagnosticItem)
			o.indexes = make(map[int64]string)
		}
		if _, exists := o.items[key]; !exists && len(o.items) >= responsesDiagnosticItems {
			o.trackingLimited = true
			return
		}
		if _, exists := o.indexes[index]; index >= 0 && !exists && len(o.indexes) >= responsesDiagnosticItems {
			o.trackingLimited = true
			return
		}
		kind := responsesDiagnosticLabel(item.Get("type").String())
		o.items[strings.Clone(key)] = responsesDiagnosticItem{kind: kind, done: event == "response.output_item.done"}
		if index >= 0 {
			o.indexes[index] = strings.Clone(key)
		}
		o.lastItem, o.lastItemType = strings.Clone(key), kind
	case "response.output_text.delta":
		if o.trackingLimited {
			return
		}
		state, exists := o.items[key]
		reason := ""
		switch {
		case o.terminal:
			reason = "text_delta_after_response_done"
		case !exists:
			reason = "text_delta_without_item"
		case state.done:
			reason = "text_delta_after_item_done"
		case state.kind != "message":
			reason = "text_delta_for_non_message"
		case index >= 0 && o.indexes[index] != "" && o.indexes[index] != key:
			reason = "text_delta_item_index_mismatch"
		case o.lastItem != "" && o.lastItem != key:
			// Responses permits overlapping items. This is a Codex compatibility
			// risk, not proof that the upstream violated the protocol.
			reason = "text_delta_after_item_interleaving"
		}
		if reason != "" {
			o.issue(reason, key, log.Fields{"item_id": responsesDiagnosticLabel(id), "output_index": index, "item_open": exists && !state.done, "last_item": responsesDiagnosticLabel(o.lastItem), "last_item_type": responsesDiagnosticLabel(o.lastItemType)})
		}
	case "response.completed", "response.incomplete", "response.failed":
		o.checkOutput(root.Get("response.output"))
		o.terminal = true
	}
}

func (o *responsesStreamObserver) checkOutput(output ojson.Result) {
	output.ForEach(func(_, item ojson.Result) bool {
		o.checkTool(item)
		return o.warnings < responsesDiagnosticWarnings
	})
}

func (o *responsesStreamObserver) checkTool(item ojson.Result) {
	// Later duplex creates can change tools outside this immutable request snapshot.
	if !o.catalog.known || o.cycles > 1 {
		return
	}
	kind := item.Get("type").String()
	if kind != "function_call" && kind != "custom_tool_call" {
		return
	}
	name, namespace := item.Get("name").String(), item.Get("namespace").String()
	qualified := name
	if namespace != "" {
		qualified = namespace + "." + name
	}
	if _, exists := o.catalog.names[qualified]; exists {
		return
	}
	if namespace == "" && o.catalog.local[name] == 1 {
		return
	}
	id, call := item.Get("id").String(), item.Get("call_id").String()
	key := call
	if key == "" {
		key = id
	}
	o.issue("undeclared_tool_call", responsesDiagnosticLabel(key)+responsesDiagnosticLabel(qualified), log.Fields{
		"item_id": responsesDiagnosticLabel(id), "call_id": responsesDiagnosticLabel(call),
		"tool_name": responsesDiagnosticLabel(name), "tool_namespace": responsesDiagnosticLabel(namespace),
		"declared_tool_count": len(o.catalog.names), "declared_tools": o.catalog.sample,
		"catalog_scope": "downstream_request",
	})
}

func (o *responsesStreamObserver) record(event responsesDiagnosticEvent) {
	if o.traceCount > 0 {
		previous := (o.traceNext + len(o.trace) - 1) % len(o.trace)
		before := &o.trace[previous]
		if before.kind == event.kind && before.item == event.item && before.index == event.index {
			before.sequence, before.count = event.sequence, before.count+1
			return
		}
	}
	event.kind, event.item = responsesDiagnosticLabel(event.kind), responsesDiagnosticLabel(event.item)
	o.trace[o.traceNext] = event
	o.traceNext = (o.traceNext + 1) % len(o.trace)
	if o.traceCount < len(o.trace) {
		o.traceCount++
	}
}

func (o *responsesStreamObserver) issue(reason, key string, fields log.Fields) {
	if o.warnings >= responsesDiagnosticWarnings {
		return
	}
	key = reason + ":" + key
	if _, exists := o.warned[key]; exists {
		return
	}
	if o.warned == nil {
		o.warned = make(map[string]struct{})
	}
	o.warned[strings.Clone(key)] = struct{}{}
	o.warnings++
	trace := make([]string, 0, o.traceCount)
	for i := 0; i < o.traceCount; i++ {
		event := o.trace[(o.traceNext-o.traceCount+i+len(o.trace))%len(o.trace)]
		trace = append(trace, fmt.Sprintf("%s item=%s index=%d seq=%d count=%d", event.kind, event.item, event.index, event.sequence, event.count))
	}
	fields["diagnostic"], fields["response_id"], fields["recent_events"] = reason, o.responseID, trace
	o.logger.WithFields(fields).Warn("responses stream diagnostic")
}
