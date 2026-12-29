package openai

import (
	"bytes"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

const (
	codexTextProgressBytes  = 64 << 10
	codexTextProgressFrames = 64
)

// Delay only synthetic SIWC progress while a message is open. Codex tracks a
// current item; an interleaved progress done otherwise clears that message.
// Real reasoning, text, tool identities, and terminal output remain untouched.
type codexTextCompatibility struct {
	messageID       string
	messageIndex    int64
	messageOpen     bool
	pending         []codexTextFrame
	pendingBytes    int
	progressStarted map[string]bool
	disabled        bool
	renumber        bool
	lastSequence    int64
	hasSequence     bool
}

type codexTextFrame struct {
	payload []byte
	sse     []byte
	kind    string
}

func (s *codexTextCompatibility) sseFrame(frame []byte) [][]byte {
	if s == nil {
		return [][]byte{frame}
	}
	payload, ok := responsesSSEDataPayload(frame)
	if !ok {
		return [][]byte{frame}
	}
	events := s.accept(codexTextFrame{payload: payload, sse: frame, kind: responsesSSEEventName(frame)})
	frames := make([][]byte, 0, len(events))
	for _, event := range events {
		frames = append(frames, event.sse)
	}
	return frames
}

func (s *codexTextCompatibility) event(payload []byte) [][]byte {
	if s == nil {
		return [][]byte{payload}
	}
	events := s.accept(codexTextFrame{payload: payload})
	payloads := make([][]byte, 0, len(events))
	for _, event := range events {
		payloads = append(payloads, event.payload)
	}
	return payloads
}

func (s *codexTextCompatibility) accept(frame codexTextFrame) []codexTextFrame {
	root := ojson.ParseBytes(frame.payload)
	if kind := root.Get("type").String(); kind != "" {
		frame.kind = kind
	}
	if bytes.Equal(bytes.TrimSpace(frame.payload), []byte("[DONE]")) {
		frame.kind = "[DONE]"
	}
	if frame.kind == "response.created" {
		output := s.drain()
		*s = codexTextCompatibility{}
		return append(output, s.emit(frame))
	}
	if responsesSSETerminalEvent(frame.kind) || responsesSSEErrorEvent(frame.kind) || frame.kind == "response.done" || frame.kind == "[DONE]" ||
		(len(s.pending) > 0 && responsesSSEPayloadHasErrorForEvent(frame.kind, frame.payload)) {
		output := s.drain()
		s.messageOpen = false
		return append(output, s.emit(frame))
	}
	item := root.Get("item")
	id := item.Get("id").String()
	if id == "" {
		id = root.Get("item_id").String()
	}
	progress := strings.HasPrefix(id, "rs_siwc_progress_") && len(id) <= 256
	progressItem := progress && item.Get("type").String() == "reasoning" && (frame.kind == "response.output_item.added" || frame.kind == "response.output_item.done")
	progressPart := progress && s.progressStarted[id] && strings.HasPrefix(frame.kind, "response.reasoning")
	if s.messageOpen && !s.disabled && (progressItem || progressPart) {
		size := len(frame.payload) + len(frame.sse)
		if len(s.pending) >= codexTextProgressFrames || size > codexTextProgressBytes-s.pendingBytes {
			// Fail open with a bounded queue instead of dropping any progress.
			output := s.drain()
			s.disabled = true
			return append(output, s.emit(frame))
		}
		s.renumber = true
		frame.payload, frame.sse, frame.kind = bytes.Clone(frame.payload), bytes.Clone(frame.sse), strings.Clone(frame.kind)
		s.pending = append(s.pending, frame)
		s.pendingBytes += size
		if frame.kind == "response.output_item.added" {
			if s.progressStarted == nil {
				s.progressStarted = make(map[string]bool)
			}
			s.progressStarted[strings.Clone(id)] = true
		}
		return nil
	}
	if frame.kind == "response.output_item.added" {
		output := s.drain()
		s.messageOpen = item.Get("type").String() == "message"
		s.messageID = ""
		if len(id) <= 256 {
			s.messageID = strings.Clone(id)
		}
		s.messageIndex = -1
		if index := root.Get("output_index"); index.Type == ojson.Number {
			s.messageIndex = index.Int()
		}
		s.messageOpen = s.messageOpen && (s.messageID != "" || s.messageIndex >= 0)
		return append(output, s.emit(frame))
	}
	if frame.kind == "response.output_item.done" && s.messageOpen {
		matches := id != "" && id == s.messageID
		if id == "" || s.messageID == "" {
			index := root.Get("output_index")
			matches = index.Type == ojson.Number && s.messageIndex >= 0 && index.Int() == s.messageIndex
		}
		if matches {
			s.messageOpen = false
			output := []codexTextFrame{s.emit(frame)}
			return append(output, s.drain()...)
		}
	}
	return []codexTextFrame{s.emit(frame)}
}

func (s *codexTextCompatibility) emit(frame codexTextFrame) codexTextFrame {
	if sequence, ok := responsesPayloadSequenceNumber(frame.payload); ok {
		if s.renumber && s.hasSequence && s.lastSequence < int64(^uint64(0)>>1) {
			next := s.lastSequence + 1
			if sequence != next {
				doc := ojson.NewDoc(frame.payload)
				if err := doc.Set("sequence_number", next); err == nil {
					frame.payload = doc.Bytes()
					if frame.sse != nil {
						frame.sse = responsesSSEFrameWithData(frame.sse, frame.payload)
					}
					sequence = next
				}
			}
		}
		s.lastSequence, s.hasSequence = sequence, true
	}
	return frame
}

func (s *codexTextCompatibility) drain() []codexTextFrame {
	if s == nil {
		return nil
	}
	pending := s.pending
	s.pending, s.pendingBytes, s.progressStarted = nil, 0, nil
	for i := range pending {
		pending[i] = s.emit(pending[i])
	}
	return pending
}

func (s *codexTextCompatibility) flushSSE() [][]byte {
	pending := s.drain()
	frames := make([][]byte, 0, len(pending))
	for _, frame := range pending {
		frames = append(frames, frame.sse)
	}
	return frames
}

func (s *codexTextCompatibility) flushEvents() [][]byte {
	pending := s.drain()
	payloads := make([][]byte, 0, len(pending))
	for _, frame := range pending {
		payloads = append(payloads, frame.payload)
	}
	return payloads
}
