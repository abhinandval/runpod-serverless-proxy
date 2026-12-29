package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abhinandval/runpod-serverless-proxy/internal/agent"
	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
)

const testConfig = `
gateway:
  api_keys: ["gw-key"]
fleet:
  inference_key: "runpod-key"
units:
  u1:
    engine: llama.cpp
    url: https://unit.test
    timeouts: {cold_start: 2s, request: 5s}
models:
  qwen:
    unit: u1
    aliases: [gpt-4o-mini]
`

// fakeUnit plays a RunPod load balancer with one agent behind it. Each status
// poll returns the next scripted phase; the last one repeats.
type fakeUnit struct {
	mu       sync.Mutex
	phases   []agent.Phase
	polls    int
	requests []map[string]any // decoded bodies of forwarded requests
	auth     []string
	goCold   int                                // the next N forwarded requests are answered "not ready"
	answer   func(*http.Request) *http.Response // replaces the engine's answer when set
}

func (f *fakeUnit) phase() agent.Phase {
	if len(f.phases) == 0 {
		return agent.PhaseReady
	}
	return f.phases[0]
}

func (f *fakeUnit) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, ctype, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{"Content-Type": {ctype}, "X-Runpod-Worker-Id": {"w1"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if r.URL.Path == "/agent/status" {
		f.polls++
		p := f.phase()
		if len(f.phases) > 1 {
			f.phases = f.phases[1:]
		}
		st := agent.Status{Phase: p, Engine: "llama.cpp", Model: "engine-model"}
		if p == agent.PhaseFailed {
			st.Error = "llama.cpp exited while loading"
		}
		raw, _ := json.Marshal(st)
		return reply(200, "application/json", string(raw))
	}
	if f.goCold > 0 || f.phase() != agent.PhaseReady {
		if f.goCold > 0 {
			f.goCold--
		}
		return reply(503, "application/json", `{"error":{"type":"unit_not_ready"}}`)
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	f.requests = append(f.requests, body)
	f.auth = append(f.auth, r.Header.Get("Authorization")+"|"+r.Header.Get("X-Api-Key"))
	if f.answer != nil {
		return f.answer(r), nil
	}
	if body["stream"] == true {
		if strings.HasPrefix(r.URL.Path, "/v1/messages") {
			return reply(200, "text/event-stream", "event: message_start\ndata: {}\n\nevent: message_stop\ndata: {}\n\n")
		}
		return reply(200, "text/event-stream", "data: hello\n\ndata: [DONE]\n\n")
	}
	return reply(200, "application/json", `{"ok":true}`)
}

func newTestGateway(t *testing.T, f *fakeUnit) *Gateway {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	g, err := New(cfg, f)
	if err != nil {
		t.Fatal(err)
	}
	g.PollEvery, g.KeepAliveEvery, g.ReadyTTL = 15*time.Millisecond, 4*time.Millisecond, time.Minute
	g.CommitAfter, g.ColdAfter = 4*time.Millisecond, 250*time.Millisecond
	return g
}

func do(g *Gateway, method, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, r)
	return rec
}

func TestAuthModelsAndUnknownModel(t *testing.T) {
	g := newTestGateway(t, &fakeUnit{})

	if rec := do(g, "POST", "/v1/chat/completions", "wrong", `{"model":"qwen"}`); rec.Code != 401 || !strings.Contains(rec.Body.String(), `"error":{`) {
		t.Errorf("bad key = %d %s", rec.Code, rec.Body)
	}
	// Anthropic clients send the key in x-api-key and expect Anthropic's error shape.
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"nope"}`))
	r.Header.Set("x-api-key", "gw-key")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, r)
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"type":"error"`) || rec.Header().Get("X-Request-Id") == "" {
		t.Errorf("unknown model = %d %s", rec.Code, rec.Body)
	}

	rec = do(g, "GET", "/v1/models", "gw-key", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"qwen"`) || strings.Contains(rec.Body.String(), "gpt-4o-mini") {
		t.Errorf("models = %d %s", rec.Code, rec.Body)
	}
	if rec := do(g, "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Errorf("healthz = %d", rec.Code)
	}
}

func TestColdStreamingRequestIsKeptAliveThenServed(t *testing.T) {
	f := &fakeUnit{phases: []agent.Phase{agent.PhaseDownloading, agent.PhaseLoading, agent.PhaseReady}}
	g := newTestGateway(t, f)

	rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"gpt-4o-mini","stream":true,"messages":[]}`)
	out := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d content-type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	ka, data := strings.Index(out, ": keep-alive"), strings.Index(out, "data: hello")
	if ka < 0 || data < 0 || ka > data {
		t.Errorf("want keep-alives before the engine's data, got %q", out)
	}
	// The alias is rewritten to the engine's own model name, and the unit is
	// called with the fleet key, never the client's.
	if len(f.requests) != 1 || f.requests[0]["model"] != "engine-model" || f.auth[0] != "Bearer runpod-key|" {
		t.Errorf("forwarded %v auth %v", f.requests, f.auth)
	}

	// Warm now: the next request goes straight through with no status poll.
	polls := f.polls
	rec = do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen","stream":true}`)
	if strings.Contains(rec.Body.String(), "keep-alive") || f.polls != polls || !strings.Contains(rec.Body.String(), "data: hello") {
		t.Errorf("warm request: polls %d -> %d, body %q", polls, f.polls, rec.Body)
	}
}

func TestColdAnthropicStreamGetsPingEvents(t *testing.T) {
	f := &fakeUnit{phases: []agent.Phase{agent.PhaseLoading, agent.PhaseLoading, agent.PhaseReady}}
	g := newTestGateway(t, f)
	out := do(g, "POST", "/v1/messages", "gw-key", `{"model":"qwen","stream":true}`).Body.String()
	ping, start := strings.Index(out, "event: ping"), strings.Index(out, "event: message_start")
	if ping < 0 || start < 0 || ping > start || strings.Contains(out, ": keep-alive") {
		t.Errorf("want ping events before message_start, got %q", out)
	}
}

func TestColdNonStreamingRequestWaitsSilently(t *testing.T) {
	f := &fakeUnit{phases: []agent.Phase{agent.PhaseDownloading, agent.PhaseReady}}
	g := newTestGateway(t, f)
	rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`)
	if rec.Code != 200 || rec.Body.String() != `{"ok":true}` || rec.Header().Get("X-Runpod-Worker-Id") != "w1" {
		t.Errorf("got %d %q headers %v", rec.Code, rec.Body, rec.Header())
	}
}

func TestFailedUnit(t *testing.T) {
	g := newTestGateway(t, &fakeUnit{phases: []agent.Phase{agent.PhaseFailed}})
	rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`)
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "exited while loading") {
		t.Errorf("non-streaming: %d %s", rec.Code, rec.Body)
	}
	// A streaming client that has waited already has its 200, so the error
	// arrives in the stream.
	g = newTestGateway(t, &fakeUnit{phases: []agent.Phase{agent.PhaseLoading, agent.PhaseLoading, agent.PhaseFailed}})
	out := do(g, "POST", "/v1/messages", "gw-key", `{"model":"qwen","stream":true}`)
	if out.Code != 200 || !strings.Contains(out.Body.String(), "event: error") || !strings.Contains(out.Body.String(), "exited while loading") {
		t.Errorf("streaming: %d %s", out.Code, out.Body)
	}
}

// scriptedBody yields each chunk after a delay, then err.
type scriptedBody struct {
	delay  time.Duration
	chunks []string
	err    error
}

func (b *scriptedBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)
	if len(b.chunks) == 0 {
		return 0, b.err
	}
	n := copy(p, b.chunks[0])
	b.chunks = b.chunks[1:]
	return n, nil
}

func (b *scriptedBody) Close() error { return nil }

func answer(code int, ctype string, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{"Content-Type": {ctype}}, Body: body}
}

func TestQuickEngineErrorKeepsItsStatusOnAStream(t *testing.T) {
	f := &fakeUnit{answer: func(*http.Request) *http.Response {
		return answer(400, "application/json", io.NopCloser(strings.NewReader(`{"error":"prompt too long"}`)))
	}}
	g := newTestGateway(t, f)
	g.CommitAfter = time.Minute
	// The unit is up, but the gateway has not checked yet and must poll first.
	rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen","stream":true}`)
	if rec.Code != 400 || rec.Body.String() != `{"error":"prompt too long"}` || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("got %d %q headers %v", rec.Code, rec.Body, rec.Header())
	}
}

func TestQuickUnitFailureKeepsItsStatusOnAStream(t *testing.T) {
	g := newTestGateway(t, &fakeUnit{phases: []agent.Phase{agent.PhaseFailed}})
	g.CommitAfter = time.Minute
	rec := do(g, "POST", "/v1/messages", "gw-key", `{"model":"qwen","stream":true}`)
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "30" {
		t.Errorf("got %d %q headers %v", rec.Code, rec.Body, rec.Header())
	}
}

func TestKeepAlivesLastUntilTheEnginesFirstByte(t *testing.T) {
	slowHeaders := func(*http.Request) *http.Response {
		time.Sleep(60 * time.Millisecond)
		return answer(200, "text/event-stream", io.NopCloser(strings.NewReader("data: hello\n\n")))
	}
	slowBody := func(*http.Request) *http.Response {
		return answer(200, "text/event-stream", &scriptedBody{delay: 60 * time.Millisecond, chunks: []string{"data: hello\n\n"}, err: io.EOF})
	}
	for name, a := range map[string]func(*http.Request) *http.Response{"slow headers": slowHeaders, "slow body": slowBody} {
		t.Run(name, func(t *testing.T) {
			g := newTestGateway(t, &fakeUnit{answer: a})
			g.models["qwen"].readyAt = time.Now() // warm, so all the silence is the engine's
			out := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen","stream":true}`).Body.String()
			ka, data := strings.Index(out, ": keep-alive"), strings.Index(out, "data: hello")
			if ka < 0 || data < ka || strings.Contains(out[data:], "keep-alive") {
				t.Errorf("want keep-alives only before the engine's data, got %q", out)
			}
		})
	}
}

func TestRequestThatHitsItsLimitIsNotSentAgain(t *testing.T) {
	for _, warm := range []bool{true, false} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/agent/status" {
				json.NewEncoder(w).Encode(agent.Status{Phase: agent.PhaseReady})
				return
			}
			calls.Add(1)
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done() // the engine never answers
		}))
		g := newTestGateway(t, &fakeUnit{})
		g.client = srv.Client()
		u := g.models["qwen"]
		u.baseURL, u.request = srv.URL, 50*time.Millisecond
		if warm {
			u.readyAt = time.Now()
		}
		rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`)
		if rec.Code != 504 || !strings.Contains(rec.Body.String(), "time limit") || calls.Load() != 1 {
			t.Errorf("warm %v: got %d %s after %d calls, want 504 after 1", warm, rec.Code, rec.Body, calls.Load())
		}
		if !g.knownReady(u) {
			t.Errorf("warm %v: a slow request made the gateway think the unit went cold", warm)
		}
		srv.Close()
	}
}

func TestCutOffStreamEndsWithAnError(t *testing.T) {
	for _, tc := range []struct {
		path, want string
		err        error
	}{
		{"/v1/chat/completions", `data: {"error":`, io.ErrUnexpectedEOF},
		{"/v1/messages", "event: error", io.ErrUnexpectedEOF},
		{"/v1/messages", "time limit", context.DeadlineExceeded},
	} {
		g := newTestGateway(t, &fakeUnit{answer: func(*http.Request) *http.Response {
			return answer(200, "text/event-stream", &scriptedBody{chunks: []string{"data: part"}, err: tc.err})
		}})
		out := do(g, "POST", tc.path, "gw-key", `{"model":"qwen","stream":true}`).Body.String()
		if !strings.Contains(out, "data: part\n\n") || !strings.Contains(out, tc.want) {
			t.Errorf("%s after %v: got %q", tc.path, tc.err, out)
		}
	}
}

func TestCutOffNonStreamingResponseIsNotReportedAsComplete(t *testing.T) {
	g := newTestGateway(t, &fakeUnit{answer: func(*http.Request) *http.Response {
		return answer(200, "application/json", &scriptedBody{chunks: []string{`{"ok":`}, err: io.ErrUnexpectedEOF})
	}})
	srv := httptest.NewServer(g)
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"qwen"}`))
	req.Header.Set("Authorization", "Bearer gw-key")
	resp, err := srv.Client().Do(req)
	if err != nil {
		return // the connection dropped before the headers arrived
	}
	defer resp.Body.Close()
	if raw, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("the client read %q as a complete response", raw)
	}
}

func TestColdStartTimeout(t *testing.T) {
	g := newTestGateway(t, &fakeUnit{phases: []agent.Phase{agent.PhaseDownloading}})
	g.models["qwen"].coldStart = 60 * time.Millisecond
	rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`)
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "not ready within") {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
}

func TestConcurrentRequestsShareOneWakeUp(t *testing.T) {
	f := &fakeUnit{phases: []agent.Phase{agent.PhaseLoading, agent.PhaseLoading, agent.PhaseReady}}
	g := newTestGateway(t, f)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`); rec.Code != 200 {
				t.Errorf("got %d %s", rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	if n := g.models["qwen"].wakeCount; n != 1 {
		t.Errorf("wake-ups = %d, want 1", n)
	}
	if len(f.requests) != 6 {
		t.Errorf("forwarded %d requests, want 6", len(f.requests))
	}
}

func TestUnitThatWentColdIsWokenAgain(t *testing.T) {
	f := &fakeUnit{}
	g := newTestGateway(t, f)
	do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`) // first wake
	f.mu.Lock()
	f.goCold = 1 // the worker scaled down behind the gateway's back
	f.mu.Unlock()
	rec := do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen"}`)
	if rec.Code != 200 || rec.Body.String() != `{"ok":true}` {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
	if n := g.models["qwen"].wakeCount; n != 2 {
		t.Errorf("wake-ups = %d, want 2", n)
	}
}

func TestClientDisconnectStopsWaiting(t *testing.T) {
	g := newTestGateway(t, &fakeUnit{phases: []agent.Phase{agent.PhaseDownloading}})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"qwen"}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer gw-key")
	done := make(chan struct{})
	go func() { g.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler kept waiting after the client went away")
	}
}

func TestSystemMessagesInsideAnthropicConversationAreDemoted(t *testing.T) {
	f := &fakeUnit{}
	g := newTestGateway(t, f)
	body := `{"model":"qwen","system":[{"type":"text","text":"top"}],"messages":[
		{"role":"user","content":[{"type":"text","text":"hi"}]},
		{"role":"system","content":[{"type":"text","text":"mid","cache_control":{"type":"ephemeral"}}]},
		{"role":"system","content":"plain"}]}`
	if rec := do(g, "POST", "/v1/messages", "gw-key", body); rec.Code != 200 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	got := plainJSON(f.requests[0])
	if strings.Contains(got, `"role":"system"`) {
		t.Errorf("a system-role message was forwarded: %s", got)
	}
	for _, want := range []string{"<system-reminder>\\nmid\\n</system-reminder>", "<system-reminder>\\nplain\\n</system-reminder>", `"system":[{"text":"top"`} {
		if !strings.Contains(got, want) {
			t.Errorf("forwarded body is missing %s: %s", want, got)
		}
	}
	if strings.Contains(got, "cache_control") {
		t.Errorf("cache_control was kept on a rewritten block: %s", got)
	}

	// OpenAI requests are left alone: a system message there is ordinary.
	do(g, "POST", "/v1/chat/completions", "gw-key", `{"model":"qwen","messages":[{"role":"user","content":"a"},{"role":"system","content":"b"}]}`)
	if got := plainJSON(f.requests[1]); !strings.Contains(got, `"role":"system"`) {
		t.Errorf("OpenAI request was rewritten: %s", got)
	}
}

// plainJSON encodes without escaping < and >, so tests can match tags as written.
func plainJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return b.String()
}
