package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abhinandval/runpod-serverless-proxy/internal/agent"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
)

type memory struct {
	mu       sync.Mutex
	requests []record.Request
	events   []record.UnitEvent
}

func (m *memory) Request(r record.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, r)
	m.mu.Unlock()
}

func (m *memory) UnitEvent(e record.UnitEvent) {
	m.mu.Lock()
	m.events = append(m.events, e)
	m.mu.Unlock()
}

func recorded(t *testing.T, f *fakeUnit) (*Gateway, *memory) {
	g, m := newTestGateway(t, f), &memory{}
	g.Records = m
	return g, m
}

func num(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

const openAIStream = `data: {"choices":[{"delta":{"content":"say \"usage\""}}],"usage":null}` + "\n\n" +
	`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"
const usageChunk = `data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":8}}}` + "\n\n"

func TestStreamUsageIsCountedAndHiddenUnlessAskedFor(t *testing.T) {
	// The whole stream arrives in small pieces that ignore event boundaries.
	full := openAIStream + usageChunk + "data: [DONE]\n\n"
	for _, tc := range []struct{ options, want string }{
		{``, openAIStream + "data: [DONE]\n\n"},
		{`,"stream_options":null`, openAIStream + "data: [DONE]\n\n"},
		{`,"stream_options":{"include_usage":true}`, full},
	} {
		f := &fakeUnit{answer: func(*http.Request) *http.Response {
			var pieces []string
			for s := full; s != ""; {
				n := min(7, len(s))
				pieces, s = append(pieces, s[:n]), s[n:]
			}
			return answer(200, "text/event-stream", &scriptedBody{chunks: pieces, err: io.EOF})
		}}
		g, m := recorded(t, f)
		g.CommitAfter = time.Minute
		out := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"gpt-4o-mini","stream":true`+tc.options+`}`).Body.String()
		if out != tc.want {
			t.Errorf("options %q: client got\n%q\nwant\n%q", tc.options, out, tc.want)
		}
		if asked := plainJSON(f.requests[0]); !strings.Contains(asked, `"include_usage":true`) {
			t.Errorf("options %q: engine was not asked for usage: %s", tc.options, asked)
		}
		r := m.requests[0]
		if num(r.InputTokens) != 20 || num(r.OutputTokens) != 5 || num(r.CachedInputTokens) != 8 || r.Status != record.Completed {
			t.Errorf("options %q: recorded %d/%d/%d %s", tc.options, num(r.InputTokens), num(r.OutputTokens), num(r.CachedInputTokens), r.Status)
		}
		if r.Model != "qwen" || r.RequestedModel != "gpt-4o-mini" || r.Unit != "u1" || !r.Stream || r.HTTPStatus != 200 || r.FirstByteAt.IsZero() || r.ForwardedAt.IsZero() {
			t.Errorf("recorded %+v", r)
		}
		if r.KeyLabel != keyLabel("gw-key") || strings.Contains(r.KeyLabel, "gw-key") {
			t.Errorf("key label %q", r.KeyLabel)
		}
	}
}

func TestUsageOfOtherFormats(t *testing.T) {
	anthropic := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":10,\"cache_creation_input_tokens\":2,\"output_tokens\":1}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for name, tc := range map[string]struct {
		path, ctype, body string
		in, cached, out   int64
	}{
		"anthropic stream":  {"/v1/messages", "text/event-stream", anthropic, 15, 10, 42},
		"anthropic":         {"/v1/messages", "application/json", `{"usage":{"input_tokens":3,"output_tokens":4}}`, 3, -1, 4},
		"openai":            {"/v1/chat/completions", "application/json", `{"choices":[{}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`, 7, -1, 2},
		"openai responses":  {"/v1/responses", "text/event-stream", "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":9,\"output_tokens\":1,\"input_tokens_details\":{\"cached_tokens\":4}}}}\r\n\r\n", 9, 4, 1},
		"no usage reported": {"/v1/chat/completions", "application/json", `{"ok":true}`, -1, -1, -1},
	} {
		g, m := recorded(t, &fakeUnit{answer: func(*http.Request) *http.Response {
			return answer(200, tc.ctype, io.NopCloser(strings.NewReader(tc.body)))
		}})
		stream := "false"
		if tc.ctype == "text/event-stream" {
			stream = "true"
		}
		if out := do(g, "POST", tc.path, "gw-key", `{"model":"qwen","stream":`+stream+`}`).Body.String(); !strings.HasSuffix(out, tc.body) {
			t.Errorf("%s: response was changed: %q", name, out)
		}
		r := m.requests[0]
		if num(r.InputTokens) != tc.in || num(r.CachedInputTokens) != tc.cached || num(r.OutputTokens) != tc.out {
			t.Errorf("%s: recorded %d/%d/%d", name, num(r.InputTokens), num(r.CachedInputTokens), num(r.OutputTokens))
		}
	}
}

func TestHowARequestEndedIsRecorded(t *testing.T) {
	const secret = "my secret prompt"
	engineError := func(*http.Request) *http.Response {
		return answer(400, "application/json", io.NopCloser(strings.NewReader(`{"error":"bad: `+secret+`"}`)))
	}
	cut := func(err error) func(*http.Request) *http.Response {
		return func(*http.Request) *http.Response {
			return answer(200, "text/event-stream", &scriptedBody{chunks: []string{"data: part\n\n"}, err: err})
		}
	}
	for name, tc := range map[string]struct {
		body   string
		unit   *fakeUnit
		status record.Status
		http   int
		cold   bool
	}{
		"unknown model":     {`{"model":"nope"}`, &fakeUnit{}, record.Failed, 404, false},
		"not json":          {`nope`, &fakeUnit{}, record.Failed, 400, false},
		"engine error":      {`{"model":"qwen"}`, &fakeUnit{answer: engineError}, record.Failed, 400, false},
		"error in stream":   {`{"model":"qwen","stream":true}`, &fakeUnit{answer: engineError, phases: []agent.Phase{"loading", "loading", "ready"}}, record.Failed, 200, true},
		"cut off":           {`{"model":"qwen","stream":true}`, &fakeUnit{answer: cut(io.ErrUnexpectedEOF)}, record.Failed, 200, false},
		"over the limit":    {`{"model":"qwen","stream":true}`, &fakeUnit{answer: cut(context.DeadlineExceeded)}, record.TimedOut, 200, false},
		"unit never ready":  {`{"model":"qwen"}`, &fakeUnit{phases: []agent.Phase{"loading"}}, record.TimedOut, 503, true},
		"unit failed":       {`{"model":"qwen"}`, &fakeUnit{phases: []agent.Phase{"failed"}}, record.Failed, 503, true},
		"cold but complete": {`{"model":"qwen"}`, &fakeUnit{phases: []agent.Phase{"loading", "ready"}}, record.Completed, 200, true},
	} {
		g, m := recorded(t, tc.unit)
		g.models["qwen"].coldStart = 60 * time.Millisecond
		do(g, "POST", "/v1/chat/completions", "gw-key", tc.body)
		if len(m.requests) != 1 {
			t.Errorf("%s: %d records, want 1", name, len(m.requests))
			continue
		}
		r := m.requests[0]
		if r.Status != tc.status || r.HTTPStatus != tc.http || r.ColdStart != tc.cold || (r.Error == "") != (tc.status == record.Completed) {
			t.Errorf("%s: recorded %s http %d cold %v error %q", name, r.Status, r.HTTPStatus, r.ColdStart, r.Error)
		}
		if raw, _ := json.Marshal(r); strings.Contains(string(raw), secret) {
			t.Errorf("%s: the prompt leaked into the record: %s", name, raw)
		}
	}

	g, m := recorded(t, &fakeUnit{})
	do(g, "POST", "/v1/chat/completions", "wrong", `{"model":"qwen"}`)
	if len(m.requests) != 0 {
		t.Error("a request without a valid key was recorded")
	}
}

// hangUp is a client that disconnects once it has seen the given text.
type hangUp struct {
	*httptest.ResponseRecorder
	after  string
	cancel func()
}

func (h *hangUp) Write(p []byte) (int, error) {
	n, err := h.ResponseRecorder.Write(p)
	if strings.Contains(h.Body.String(), h.after) {
		h.cancel()
	}
	return n, err
}

func TestClientThatHangsUp(t *testing.T) {
	for after, want := range map[string]record.Status{"data: one": record.Cancelled, "[DONE]": record.Completed} {
		chunks := []string{"data: one\n\n"}
		if after == "[DONE]" {
			chunks = append(chunks, "data: [DONE]\n\n")
		}
		g, m := recorded(t, &fakeUnit{answer: func(*http.Request) *http.Response {
			return answer(200, "text/event-stream", &scriptedBody{chunks: chunks, err: context.Canceled})
		}})
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"qwen","stream":true}`)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer gw-key")
		g.ServeHTTP(&hangUp{httptest.NewRecorder(), after, cancel}, r)
		cancel()
		if len(m.requests) != 1 || m.requests[0].Status != want {
			t.Errorf("hang up after %q: recorded %+v, want %s", after, m.requests, want)
		}
	}
}

func TestUnitEventsFollowAColdStart(t *testing.T) {
	f := &fakeUnit{phases: []agent.Phase{"downloading", "downloading", "loading", "ready"}}
	g, m := recorded(t, f)
	g.ReadyTTL = 0 // check the unit before every request
	for i := 0; i < 3; i++ {
		do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`)
	}
	var got []string
	for _, e := range m.events {
		got = append(got, e.From+">"+e.To)
	}
	// Later checks of a unit that is still ready add nothing.
	if want := ">waking waking>downloading downloading>loading loading>ready"; strings.Join(got, " ") != want {
		t.Errorf("events %v, want %s", got, want)
	}
	if m.requests[0].ColdStart != true || m.requests[1].ColdStart {
		t.Error("only the first request waited for a cold start")
	}
}

// RunPod holds the first status call while it looks for a worker; a client
// that gives up meanwhile was still waiting for a cold start.
func TestGivingUpWhileNoWorkerAnswersIsACancelledColdStart(t *testing.T) {
	hold := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hold }))
	defer srv.Close()
	defer close(hold)
	g, m := recorded(t, &fakeUnit{})
	g.client = srv.Client()
	g.models["qwen"].baseURL = srv.URL
	g.ColdAfter = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"qwen"}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer gw-key")
	g.ServeHTTP(httptest.NewRecorder(), r)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) != 1 || m.requests[0].Status != record.Cancelled || !m.requests[0].ColdStart || len(m.events) != 1 || m.events[0].To != "waking" {
		t.Errorf("requests %+v events %+v", m.requests, m.events)
	}
}
