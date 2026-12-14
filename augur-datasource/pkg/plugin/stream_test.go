package plugin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
)

// sse builds a server-sent event stream from (event, data) pairs.
func sse(pairs ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i] != "" {
			b.WriteString("event: " + pairs[i] + "\n")
		}
		b.WriteString("data: " + pairs[i+1] + "\n\n")
	}
	return b.String()
}

type streamUpstream struct {
	mu     sync.Mutex
	body   map[string]any
	accept string
}

func sseServer(t *testing.T, stream string) (string, *streamUpstream) {
	t.Helper()
	c := &streamUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		_ = json.Unmarshal(b, &c.body)
		c.accept = r.Header.Get("Accept")
		c.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(stream))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, c
}

type ndEvent struct {
	Type    string          `json:"type"`
	Index   int             `json:"index"`
	Text    string          `json:"text"`
	Message json.RawMessage `json:"message"`
	Error   *streamError    `json:"error"`
}

func ndjson(t *testing.T, body []byte) []ndEvent {
	t.Helper()
	var out []ndEvent
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var e ndEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("not NDJSON: %q (%v)", line, err)
		}
		out = append(out, e)
	}
	return out
}

const streamBody = `{"messages":[{"role":"user","content":"hello"}],"stream":true}`

var anthropicToolStream = sse(
	"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"stop_reason":null,"usage":{"input_tokens":100,"cache_read_input_tokens":50,"output_tokens":1}}}`,
	"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	"ping", `{"type":"ping"}`,
	"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Checking "}}`,
	"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"the logs."}}`,
	"content_block_stop", `{"type":"content_block_stop","index":0}`,
	"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"query_logs","input":{}}}`,
	"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\": \"{app="}}`,
	"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\\\"api\\\"}\"}"}}`,
	"content_block_stop", `{"type":"content_block_stop","index":1}`,
	"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":42}}`,
	"message_stop", `{"type":"message_stop"}`,
)

func TestAnthropicStreamRelaysTextAndAssemblesMessage(t *testing.T) {
	url, c := sseServer(t, anthropicToolStream)
	ds := newDS(t, url, `{"authMethod":"none"}`, nil)
	s := callMessages(t, ds, streamBody, nil, &backend.User{Login: "alice"})
	if s.status != 200 || !strings.HasPrefix(s.headers["Content-Type"][0], "application/x-ndjson") {
		t.Fatalf("status %d headers %v body %s", s.status, s.headers, s.body)
	}
	if c.body["stream"] != true || c.accept != "text/event-stream" {
		t.Fatalf("upstream not asked to stream: %v accept %q", c.body, c.accept)
	}
	if s.sends < 3 {
		t.Fatalf("response was not flushed as it streamed (%d sends)", s.sends)
	}
	events := ndjson(t, s.body)
	var text strings.Builder
	for _, e := range events[:len(events)-1] {
		if e.Type == "text" {
			if e.Index != 0 {
				t.Fatalf("text for block %d", e.Index)
			}
			text.WriteString(e.Text)
		}
	}
	if text.String() != "Checking the logs." {
		t.Fatalf("streamed text %q", text.String())
	}
	last := events[len(events)-1]
	if last.Type != "message" {
		t.Fatalf("last event %+v", last)
	}
	var msg MessagesResponseForTest
	if err := json.Unmarshal(last.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.ID != "msg_1" || msg.StopReason != "tool_use" || len(msg.Content) != 2 {
		t.Fatalf("message %s", last.Message)
	}
	if msg.Content[0].Text != "Checking the logs." || msg.Content[1].Name != "query_logs" || msg.Content[1].Input["query"] != `{app="api"}` {
		t.Fatalf("content %s", last.Message)
	}
	if msg.Usage.InputTokens != 100 || msg.Usage.OutputTokens != 42 || msg.Usage.CacheRead != 50 {
		t.Fatalf("usage %+v", msg.Usage)
	}
	// Usage counts against the limits: 100 + 42 + 50/10.
	if got := ds.limiter.perUser["alice"]; got != 147 {
		t.Fatalf("recorded %d tokens", got)
	}
}

type MessagesResponseForTest struct {
	ID         string `json:"id"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type  string         `json:"type"`
		Text  string         `json:"text"`
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	} `json:"content"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		CacheRead    int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

func TestAnthropicStreamErrorAndCutOff(t *testing.T) {
	cases := []struct {
		name, stream, wantType, want string
	}{
		{"error event", sse(
			"message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5}}}`,
			"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`,
			"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		), "overloaded_error", "Overloaded"},
		{"stream ends early", sse(
			"message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[]}}`,
			"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		), "stream_interrupted", "before the answer was complete"},
		{"not JSON", "data: <html>proxy</html>\n\n", "invalid_upstream_response", "not JSON"},
		{"no content", sse(
			"message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant"}}`,
			"message_stop", `{"type":"message_stop"}`,
		), "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			url, _ := sseServer(t, c.stream)
			ds := newDS(t, url, `{"authMethod":"none"}`, nil)
			s := callMessages(t, ds, streamBody, nil, nil)
			events := ndjson(t, s.body)
			last := events[len(events)-1]
			if c.wantType == "" {
				// A message without content blocks is still a valid (empty) message.
				if last.Type != "message" {
					t.Fatalf("last %+v", last)
				}
				return
			}
			if s.status != 200 || last.Type != "error" || last.Error == nil || last.Error.Type != c.wantType || !strings.Contains(last.Error.Message, c.want) {
				t.Fatalf("status %d events %s", s.status, s.body)
			}
		})
	}
}

// Before anything is streamed, failures stay ordinary HTTP errors so the app's retries still apply.
func TestStreamRequestErrorsBeforeStreamingKeepStatus(t *testing.T) {
	srv, _ := upstream(t, 529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	ds := newDS(t, srv.URL, `{"authMethod":"none"}`, nil)
	s := callMessages(t, ds, streamBody, nil, nil)
	if s.status != 529 || errType(t, s.body) != "overloaded_error" {
		t.Fatalf("status %d body %s", s.status, s.body)
	}
}

func TestOpenAIStreamTranslated(t *testing.T) {
	stream := sse(
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{"content":"Looking"}}]}`,
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{"content":" now."}}]}`,
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"query_logs","arguments":""}}]}}]}`,
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"query\":"}}]}}]}`,
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		"", `{"id":"c1","model":"gpt","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"", `{"id":"c1","model":"gpt","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":7}}`,
		"", `[DONE]`,
	)
	url, c := sseServer(t, stream)
	ds := newDS(t, url, `{"authMethod":"none","apiFormat":"openai","messagesPath":"/v1/chat/completions"}`, nil)
	s := callMessages(t, ds, streamBody, nil, nil)
	if opts, _ := c.body["stream_options"].(map[string]any); c.body["stream"] != true || opts["include_usage"] != true {
		t.Fatalf("upstream body %v", c.body)
	}
	events := ndjson(t, s.body)
	if events[0].Type != "text" || events[0].Text != "Looking" || events[1].Text != " now." {
		t.Fatalf("events %s", s.body)
	}
	last := events[len(events)-1]
	var msg MessagesResponseForTest
	_ = json.Unmarshal(last.Message, &msg)
	if last.Type != "message" || msg.StopReason != "tool_use" || len(msg.Content) != 2 || msg.Content[1].Input["query"] != "x" || msg.Usage.OutputTokens != 7 {
		t.Fatalf("last %s", s.body)
	}
}

// Some OpenAI-compatible servers end the stream after the finish reason without [DONE].
func TestOpenAIStreamWithoutDone(t *testing.T) {
	url, _ := sseServer(t, sse(
		"", `{"id":"c","model":"m","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"", `{"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	))
	ds := newDS(t, url, `{"authMethod":"none","apiFormat":"openai"}`, nil)
	events := ndjson(t, callMessages(t, ds, streamBody, nil, nil).body)
	if last := events[len(events)-1]; last.Type != "message" || !strings.Contains(string(last.Message), `"text":"ok"`) {
		t.Fatalf("events %+v", events)
	}
}

func TestReadSSE(t *testing.T) {
	in := ": comment\nevent: a\ndata: line1\ndata: line2\n\ndata:{\"x\":1}\n\nevent: tail\ndata: no blank line at end"
	var got []string
	if err := readSSE(strings.NewReader(in), func(name string, data []byte) bool {
		got = append(got, name+"|"+string(data))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"a|line1\nline2", `|{"x":1}`, "tail|no blank line at end"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("got %q", got)
	}
}

func TestConfigReportsStreaming(t *testing.T) {
	for _, c := range []struct {
		json string
		want bool
	}{{`{"authMethod":"none","modelDiscovery":"off"}`, true}, {`{"authMethod":"none","modelDiscovery":"off","disableStreaming":true}`, false}} {
		ds := newDS(t, "http://x.example", c.json, nil)
		rec := httptest.NewRecorder()
		ds.handleConfig(rec, httptest.NewRequest(http.MethodGet, "/config", nil))
		var cfg publicConfig
		_ = json.Unmarshal(rec.Body.Bytes(), &cfg)
		if cfg.Streaming != c.want {
			t.Fatalf("%s: streaming %v", c.json, cfg.Streaming)
		}
	}
}

// Keep-alives are spaced out, however many tool-input deltas arrive.
func TestPingsAreThrottled(t *testing.T) {
	var b strings.Builder
	b.WriteString(sse("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[]}}`,
		"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"n","input":{}}}`))
	for i := 0; i < 50; i++ {
		b.WriteString(sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`))
	}
	b.WriteString(sse("content_block_stop", `{"type":"content_block_stop","index":0}`, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, "message_stop", `{"type":"message_stop"}`))
	rec := httptest.NewRecorder()
	relayStream(t.Context(), rec, strings.NewReader(b.String()), newAnthropicStream(), time.Minute)
	if n := strings.Count(rec.Body.String(), `"ping"`); n != 1 {
		t.Fatalf("%d pings", n)
	}
}
