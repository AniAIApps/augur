package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Streamed /messages responses.
//
// When the app asks for "stream": true, the proxy asks the model endpoint for server-sent events and
// relays the answer to the browser as newline-delimited JSON (application/x-ndjson), one event a line:
//
//	{"type":"text","index":0,"text":"Hel"}       text appended to content block <index>
//	{"type":"ping"}                              keep-alive while the model is busy (tool input, thinking)
//	{"type":"message","message":{...}}           the complete Messages response; always the last line on success
//	{"type":"error","error":{"type":"…","message":"…"}}   the call failed after streaming began; last line
//
// The proxy assembles the complete message itself (for both API formats), so the app gets the same
// validated response as a non-streamed call, and usage is recorded against the limits as before.
// Anything that goes wrong before the first event (limits, credentials, an upstream error status, a
// gateway that ignored "stream") is answered as an ordinary JSON response with its HTTP status, so
// the app's retry handling does not change.

const ndjsonContentType = "application/x-ndjson"

// streamEvent is what the assemblers hand back for each upstream event.
type streamEvent struct {
	text  string // text to forward (when non-empty)
	index int    // content block the text belongs to
	ping  bool
}

// streamError is an error reported by the model endpoint inside the stream.
type streamError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e *streamError) Error() string { return e.Type + ": " + e.Message }

type streamAssembler interface {
	// event handles one server-sent event. done reports that the response is complete.
	event(name string, data []byte) (out []streamEvent, done bool, err *streamError)
	// complete reports, once the stream has ended, whether the response was whole (some
	// OpenAI-compatible servers end after the finish reason without a [DONE] marker).
	complete() bool
	// result returns the assembled response in the Messages format (status >= 300: error envelope).
	result() (int, []byte)
}

// pingEvery spaces keep-alives out: tool input and thinking arrive as many small deltas.
const pingEvery = time.Second

func isEventStream(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream")
}

// relayStream reads the upstream event stream, forwards text as it arrives and finishes with the
// complete message (or an error). It returns the final body so usage can be recorded.
func relayStream(ctx context.Context, w http.ResponseWriter, body io.Reader, asm streamAssembler, timeout time.Duration) []byte {
	w.Header().Set("Content-Type", ndjsonContentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // ask nginx-style reverse proxies not to buffer
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		_, _ = w.Write(append(b, '\n'))
		if flusher != nil {
			flusher.Flush()
		}
	}
	fail := func(typ, msg string) {
		emit(map[string]any{"type": "error", "error": streamError{Type: typ, Message: msg}})
	}

	limited := &io.LimitedReader{R: body, N: maxResponseBytes + 1}
	done := false
	var upstreamErr *streamError
	var lastPing time.Time
	readErr := readSSE(limited, func(name string, data []byte) bool {
		events, finished, err := asm.event(name, data)
		for _, e := range events {
			switch {
			case e.ping:
				if time.Since(lastPing) >= pingEvery {
					lastPing = time.Now()
					emit(map[string]string{"type": "ping"})
				}
			case e.text != "":
				emit(map[string]any{"type": "text", "index": e.index, "text": e.text})
			}
		}
		if err != nil {
			upstreamErr = err
			return false
		}
		done = finished
		return !finished
	})

	if readErr == nil && upstreamErr == nil && ctx.Err() == nil && limited.N > 0 {
		done = done || asm.complete()
	}
	status, final := asm.result()
	switch {
	case upstreamErr != nil:
		fail(upstreamErr.Type, upstreamErr.Message)
	case done:
		if status >= 300 {
			var env struct {
				Error streamError `json:"error"`
			}
			_ = json.Unmarshal(final, &env)
			fail(env.Error.Type, env.Error.Message)
		} else {
			emit(map[string]any{"type": "message", "message": json.RawMessage(final)})
		}
	case ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		fail("timeout", fmt.Sprintf("the model call timed out after %s; raise Timeout in the model datasource", timeout))
	case ctx.Err() != nil:
		// The browser went away (Stop, closed tab): nobody is listening.
	case limited.N <= 0:
		fail("response_too_large", "the model's response is larger than the proxy accepts")
	case readErr != nil:
		fail("stream_interrupted", "the connection to the model endpoint broke while the answer was streaming: "+redact(readErr.Error()))
	default:
		fail("stream_interrupted", "the model endpoint ended the stream before the answer was complete")
	}
	return final
}

// readSSE calls fn for each server-sent event until fn returns false or the stream ends.
func readSSE(r io.Reader, fn func(name string, data []byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxResponseBytes)
	var name string
	var data bytes.Buffer
	dispatch := func() bool {
		if data.Len() == 0 && name == "" {
			return true
		}
		cont := fn(name, bytes.TrimSuffix(data.Bytes(), []byte("\n")))
		name = ""
		data.Reset()
		return cont
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if !dispatch() {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			name = value
		case "data":
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	dispatch()
	return nil
}

// ---- Anthropic Messages stream ----------------------------------------------

type anthropicStream struct {
	msg     map[string]any
	blocks  []map[string]any
	partial map[int]*strings.Builder // tool input JSON, by block index
	stopped bool
}

func newAnthropicStream() *anthropicStream {
	return &anthropicStream{partial: map[int]*strings.Builder{}}
}

func (a *anthropicStream) block(i int) map[string]any {
	for len(a.blocks) <= i {
		a.blocks = append(a.blocks, map[string]any{})
	}
	return a.blocks[i]
}

func (a *anthropicStream) event(name string, data []byte) ([]streamEvent, bool, *streamError) {
	var ev struct {
		Type         string          `json:"type"`
		Index        int             `json:"index"`
		Message      map[string]any  `json:"message"`
		ContentBlock map[string]any  `json:"content_block"`
		Delta        json.RawMessage `json:"delta"`
		Usage        map[string]any  `json:"usage"`
		Error        *streamError    `json:"error"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, false, &streamError{Type: "invalid_upstream_response", Message: "the model endpoint sent an event that is not JSON: " + truncate(string(data), 200)}
	}
	if ev.Type == "" {
		ev.Type = name
	}
	switch ev.Type {
	case "message_start":
		a.msg = ev.Message
		if a.msg == nil {
			a.msg = map[string]any{}
		}
	case "content_block_start":
		if ev.ContentBlock != nil {
			for len(a.blocks) <= ev.Index {
				a.blocks = append(a.blocks, map[string]any{})
			}
			a.blocks[ev.Index] = ev.ContentBlock
			if t, _ := ev.ContentBlock["text"].(string); t != "" && ev.ContentBlock["type"] == "text" {
				return []streamEvent{{text: t, index: ev.Index}}, false, nil
			}
		}
	case "content_block_delta":
		var d struct {
			Type        string          `json:"type"`
			Text        string          `json:"text"`
			PartialJSON string          `json:"partial_json"`
			Thinking    string          `json:"thinking"`
			Signature   string          `json:"signature"`
			Citation    json.RawMessage `json:"citation"`
		}
		_ = json.Unmarshal(ev.Delta, &d)
		b := a.block(ev.Index)
		switch d.Type {
		case "text_delta":
			prev, _ := b["text"].(string)
			b["text"] = prev + d.Text
			if d.Text != "" {
				return []streamEvent{{text: d.Text, index: ev.Index}}, false, nil
			}
		case "input_json_delta":
			sb := a.partial[ev.Index]
			if sb == nil {
				sb = &strings.Builder{}
				a.partial[ev.Index] = sb
			}
			sb.WriteString(d.PartialJSON)
			return []streamEvent{{ping: true}}, false, nil
		case "thinking_delta":
			prev, _ := b["thinking"].(string)
			b["thinking"] = prev + d.Thinking
			return []streamEvent{{ping: true}}, false, nil
		case "signature_delta":
			b["signature"] = d.Signature
		case "citations_delta":
			if len(d.Citation) > 0 {
				list, _ := b["citations"].([]any)
				var c any
				if json.Unmarshal(d.Citation, &c) == nil {
					b["citations"] = append(list, c)
				}
			}
		}
	case "content_block_stop":
		if sb := a.partial[ev.Index]; sb != nil {
			b := a.block(ev.Index)
			raw := strings.TrimSpace(sb.String())
			var input any
			if raw == "" {
				input = map[string]any{}
			} else if err := json.Unmarshal([]byte(raw), &input); err != nil || input == nil {
				input = map[string]any{"_raw_arguments": raw}
			}
			b["input"] = input
			delete(a.partial, ev.Index)
		}
	case "message_delta":
		if a.msg == nil {
			a.msg = map[string]any{}
		}
		var d map[string]any
		_ = json.Unmarshal(ev.Delta, &d)
		for k, v := range d {
			a.msg[k] = v
		}
		if ev.Usage != nil {
			u, _ := a.msg["usage"].(map[string]any)
			if u == nil {
				u = map[string]any{}
			}
			for k, v := range ev.Usage {
				if v != nil {
					u[k] = v
				}
			}
			a.msg["usage"] = u
		}
	case "message_stop":
		a.stopped = true
		return nil, true, nil
	case "ping":
		return []streamEvent{{ping: true}}, false, nil
	case "error":
		e := ev.Error
		if e == nil || e.Message == "" {
			e = &streamError{Type: "upstream_error", Message: truncate(string(data), 300)}
		}
		if e.Type == "" {
			e.Type = "upstream_error"
		}
		return nil, false, e
	}
	return nil, false, nil
}

func (a *anthropicStream) complete() bool { return a.stopped }

func (a *anthropicStream) result() (int, []byte) {
	msg := a.msg
	if msg == nil {
		msg = map[string]any{}
	}
	blocks := make([]map[string]any, 0, len(a.blocks))
	for _, b := range a.blocks {
		if len(b) > 0 {
			blocks = append(blocks, b)
		}
	}
	msg["content"] = blocks
	if _, ok := msg["type"]; !ok {
		msg["type"] = "message"
	}
	if !a.stopped {
		return http.StatusOK, mustJSON(msg) // incomplete: returned only so usage can be recorded
	}
	return checkMessagesResponse(http.StatusOK, "application/json", mustJSON(msg))
}

// ---- OpenAI Chat Completions stream ---------------------------------------------

type openAIStream struct {
	id, model, finish string
	content, refusal  strings.Builder
	tools             []*oaiToolCall
	usage             json.RawMessage
	sawChoice         bool
}

func (o *openAIStream) event(_ string, data []byte) ([]streamEvent, bool, *streamError) {
	if strings.TrimSpace(string(data)) == "[DONE]" {
		return nil, true, nil
	}
	var c struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content   *string `json:"content"`
				Refusal   *string `json:"refusal"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
		Error *streamError    `json:"error"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, false, &streamError{Type: "invalid_upstream_response", Message: "the model endpoint sent an event that is not JSON: " + truncate(string(data), 200)}
	}
	if c.Error != nil {
		if c.Error.Type == "" {
			c.Error.Type = "upstream_error"
		}
		return nil, false, c.Error
	}
	if c.ID != "" {
		o.id = c.ID
	}
	if c.Model != "" {
		o.model = c.Model
	}
	if len(c.Usage) > 0 && string(c.Usage) != "null" {
		o.usage = c.Usage
	}
	var out []streamEvent
	for _, ch := range c.Choices {
		if ch.Index != 0 {
			continue
		}
		o.sawChoice = true
		if ch.Delta.Content != nil && *ch.Delta.Content != "" {
			o.content.WriteString(*ch.Delta.Content)
			out = append(out, streamEvent{text: *ch.Delta.Content, index: 0})
		}
		if ch.Delta.Refusal != nil && *ch.Delta.Refusal != "" {
			o.refusal.WriteString(*ch.Delta.Refusal)
			out = append(out, streamEvent{text: *ch.Delta.Refusal, index: 1})
		}
		for _, tc := range ch.Delta.ToolCalls {
			for len(o.tools) <= tc.Index {
				o.tools = append(o.tools, &oaiToolCall{Type: "function"})
			}
			t := o.tools[tc.Index]
			if tc.ID != "" {
				t.ID = tc.ID
			}
			t.Function.Name += tc.Function.Name
			t.Function.Arguments += tc.Function.Arguments
			out = append(out, streamEvent{ping: true})
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			o.finish = *ch.FinishReason
		}
	}
	return out, false, nil
}

func (o *openAIStream) complete() bool { return o.finish != "" }

func (o *openAIStream) result() (int, []byte) {
	msg := map[string]any{"role": "assistant"}
	if o.content.Len() > 0 {
		msg["content"] = o.content.String()
	}
	if o.refusal.Len() > 0 {
		msg["refusal"] = o.refusal.String()
	}
	if len(o.tools) > 0 {
		msg["tool_calls"] = o.tools
	}
	resp := map[string]any{"id": o.id, "model": o.model}
	if o.sawChoice {
		resp["choices"] = []any{map[string]any{"finish_reason": o.finish, "message": msg}}
	}
	if len(o.usage) > 0 {
		resp["usage"] = o.usage
	}
	return fromOpenAI(http.StatusOK, mustJSON(resp))
}
