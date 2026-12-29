// Package gateway is the client-facing server. It accepts OpenAI- and
// Anthropic-style requests, picks the unit that serves the requested model,
// brings that unit up if it is cold while keeping the client connection alive,
// and relays the engine's response unchanged.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
)

const maxBody = 64 << 20 // largest request body accepted

// errRequestLimit means the unit took the request but did not answer within
// its request limit. It is told apart from other timeouts, such as failing to
// connect, because the engine has already spent that time on the request.
var errRequestLimit = fmt.Errorf("the request reached the unit's time limit: %w", context.DeadlineExceeded)

// Gateway serves the client API. Create it with New.
type Gateway struct {
	// Tunables; the defaults suit production and tests shorten them.
	ReadyTTL       time.Duration // how long a unit seen ready is trusted without re-checking
	PollEvery      time.Duration // delay between agent status polls during a cold start
	ColdAfter      time.Duration // a unit that takes longer than this to answer a check counts as cold
	CommitAfter    time.Duration // how long a streaming client's 200 is held back, so quick errors keep their status
	KeepAliveEvery time.Duration // delay between keep-alives sent to a waiting streaming client

	Records record.Recorder // where history goes; discarded by default

	apiKeys      []apiKey
	inferenceKey string
	client       *http.Client
	models       map[string]*unit  // model name or alias -> unit
	primary      map[string]string // model name or alias -> primary name
	modelNames   []string          // primary names, for GET /v1/models
	now          func() time.Time
	running      sync.WaitGroup // requests whose record is not written yet
}

// apiKey is a gateway key with the label that stands for it in records.
type apiKey struct{ key, label string }

// keyLabel names a key in records without revealing it.
func keyLabel(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "key_" + hex.EncodeToString(sum[:4])
}

// Wait blocks until every request has been recorded. Call it after the HTTP
// server has stopped and before closing the recorder.
func (g *Gateway) Wait() { g.running.Wait() }

// New builds a gateway from configuration. transport reaches the units; nil
// means the default transport.
func New(cfg *config.Config, transport http.RoundTripper) (*Gateway, error) {
	g := &Gateway{
		ReadyTTL: 15 * time.Second, PollEvery: 2 * time.Second, ColdAfter: 5 * time.Second,
		CommitAfter: 5 * time.Second, KeepAliveEvery: 10 * time.Second,
		Records: record.Discard{}, inferenceKey: cfg.Fleet.InferenceKey,
		client: &http.Client{Transport: transport}, // no overall timeout: streams run long
		models: map[string]*unit{}, primary: map[string]string{}, now: time.Now,
	}
	for _, k := range cfg.Gateway.APIKeys {
		g.apiKeys = append(g.apiKeys, apiKey{key: k, label: keyLabel(k)})
	}
	units := map[string]*unit{}
	for name, uc := range cfg.Units {
		if uc.BaseURL() == "" {
			return nil, fmt.Errorf("unit %s has no endpoint yet: run `gateway fleet apply`, or set its endpoint_id", name)
		}
		units[name] = &unit{name: name, engine: uc.Engine, baseURL: uc.BaseURL(),
			coldStart: time.Duration(uc.Timeouts.ColdStart), request: time.Duration(uc.Timeouts.Request)}
	}
	for name, m := range cfg.Models {
		g.modelNames = append(g.modelNames, name)
		for _, n := range append([]string{name}, m.Aliases...) {
			g.models[n], g.primary[n] = units[m.Unit], name
		}
	}
	sort.Strings(g.modelNames)
	return g, nil
}

// ServeHTTP routes client requests.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	api := apiOf(r.URL.Path)
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	id := newRequestID()
	w.Header().Set("X-Request-Id", id)
	label, ok := g.authorized(r)
	if !ok {
		writeError(w, api, http.StatusUnauthorized, "authentication_error", "missing or invalid API key")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		g.listModels(w)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/"):
		g.handle(w, r, api, id, label)
	default:
		writeError(w, api, http.StatusNotFound, "not_found_error", "no such route: "+r.Method+" "+r.URL.Path)
	}
}

// authorized accepts the gateway key as a bearer token (OpenAI clients) or in
// x-api-key (Anthropic clients), and returns the key's label.
func (g *Gateway) authorized(r *http.Request) (label string, ok bool) {
	key := r.Header.Get("x-api-key")
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		key = strings.TrimPrefix(h, "Bearer ")
	}
	for _, k := range g.apiKeys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(k.key)) == 1 {
			label, ok = k.label, true
		}
	}
	return label, ok
}

func (g *Gateway) listModels(w http.ResponseWriter) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Type    string `json:"type"` // Anthropic clients read this
		OwnedBy string `json:"owned_by"`
	}
	data := make([]model, 0, len(g.modelNames))
	for _, n := range g.modelNames {
		data = append(data, model{ID: n, Object: "model", Type: "model", OwnedBy: "runpod-serverless-proxy"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// handle runs one inference request through its lifecycle:
// resolve the unit, wake it if needed, forward, relay. However it ends, the
// request leaves one record.
func (g *Gateway) handle(w http.ResponseWriter, r *http.Request, api apiKind, id, keyLabel string) {
	ctx := r.Context()
	rec := &record.Request{ID: id, KeyLabel: keyLabel, Format: api.String(), Path: r.URL.Path, ReceivedAt: g.now()}
	out := &relay{w: w, ctx: ctx, api: api, rec: rec, now: g.now}
	g.running.Add(1)
	defer func() {
		defer g.running.Done()
		out.stop()
		out.outcome(record.Cancelled, "") // nothing else ended it, so the client did
		rec.FinishedAt = g.now()
		g.Records.Request(*rec)
	}()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		out.fail(http.StatusRequestEntityTooLarge, "invalid_request_error", "request body is too large or unreadable", 0)
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		out.fail(http.StatusBadRequest, "invalid_request_error", "request body is not a JSON object", 0)
		return
	}
	var modelName string
	json.Unmarshal(fields["model"], &modelName)
	rec.RequestedModel = modelName[:min(len(modelName), 200)]
	u := g.models[modelName]
	if u == nil {
		out.outcome(record.Failed, "unknown model")
		out.fail(http.StatusNotFound, "not_found_error", fmt.Sprintf("unknown model %q", modelName), 0)
		return
	}
	rec.Model, rec.Unit = g.primary[modelName], u.name
	json.Unmarshal(fields["stream"], &out.stream)
	rec.Stream = out.stream
	if out.stream {
		out.stripUsage = askForUsage(r.URL.Path, fields)
	}

	if api == apiAnthropic && u.engine == "llama.cpp" {
		demoteSystemMessages(fields)
	}

	// Covers waking the unit and the engine's own silence while it reads the
	// prompt; the relay ends it at the engine's first byte.
	out.keepAlive(g.CommitAfter, g.KeepAliveEvery)

	// Fast path: the unit was ready a moment ago, so send the request straight
	// away. If the unit turns out to have gone cold, the client has seen at
	// most keep-alives and the request falls through to the waiting path.
	if g.knownReady(u) {
		rec.ForwardedAt = g.now()
		resp, err := g.forward(ctx, u, r, fields)
		if err == nil && !unitGone(resp) {
			out.copy(resp, g.KeepAliveEvery)
			return
		}
		if err == nil {
			resp.Body.Close()
		} else if ctx.Err() != nil {
			return // the client went away
		} else if errors.Is(err, errRequestLimit) {
			// The unit is busy, not cold: sending the request again would only
			// double the wait and the GPU time.
			out.outcome(record.TimedOut, err.Error())
			out.fail(http.StatusGatewayTimeout, "api_error", err.Error(), 0)
			return
		}
		u.markNotReady()
	}

	// Waiting path: wake the unit first.
	rec.ColdStart, err = g.ensureReady(ctx, u)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		var late *notReadyInTime
		if errors.As(err, &late) {
			out.outcome(record.TimedOut, err.Error())
		}
		out.fail(http.StatusServiceUnavailable, "overloaded_error", err.Error(), 30)
		return
	}
	rec.ForwardedAt = g.now()
	resp, err := g.forward(ctx, u, r, fields)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRequestLimit) {
			out.outcome(record.TimedOut, err.Error())
			out.fail(http.StatusGatewayTimeout, "api_error", err.Error(), 0)
			return
		}
		u.markNotReady()
		out.fail(http.StatusBadGateway, "api_error", "the unit did not answer: "+err.Error(), 0)
		return
	}
	if unitGone(resp) {
		resp.Body.Close()
		u.markNotReady()
		out.fail(http.StatusServiceUnavailable, "overloaded_error", "the unit stopped being ready; retry", 10)
		return
	}
	out.copy(resp, g.KeepAliveEvery)
}

// hopHeaders are not forwarded in either direction. Credentials are dropped
// too: the unit is called with the fleet's inference key, never the client's.
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Authorization": true, "X-Api-Key": true, "Content-Length": true, "Host": true, "Accept-Encoding": true,
}

// forward sends the request to the unit with the model name rewritten to the
// one the engine serves. The response body is the caller's to close.
func (g *Gateway) forward(ctx context.Context, u *unit, r *http.Request, fields map[string]json.RawMessage) (*http.Response, error) {
	if name := u.engineModel(); name != "" {
		raw, _ := json.Marshal(name)
		fields["model"] = raw
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	target := u.baseURL + r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	// The per-request limit covers the whole exchange, so the cancel function
	// travels with the body and runs when the relay closes it.
	rctx, cancel := context.WithTimeoutCause(ctx, u.request, errRequestLimit)
	req, err := http.NewRequestWithContext(rctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, err
	}
	for k, vs := range r.Header {
		if !hopHeaders[http.CanonicalHeaderKey(k)] {
			req.Header[k] = vs
		}
	}
	req.Header.Set("Authorization", "Bearer "+g.inferenceKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		if context.Cause(rctx) == errRequestLimit {
			err = errRequestLimit
		}
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// unitGone reports whether a response means "the unit is not ready" rather
// than an answer from the engine: the agent's 503 before ready, or RunPod's
// 400 when no worker came up in time.
func unitGone(resp *http.Response) bool {
	if resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusBadRequest {
		return false
	}
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
	s := string(peek)
	return strings.Contains(s, "unit_not_ready") || strings.Contains(s, "timed out waiting for worker")
}

func newRequestID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "req_" + fmt.Sprint(time.Now().UnixNano())
	}
	return "req_" + hex.EncodeToString(b)
}
