package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// apiKind is the wire format a client speaks; errors and keep-alives differ.
type apiKind int

const (
	apiOpenAI apiKind = iota
	apiAnthropic
)

func apiOf(path string) apiKind {
	if strings.HasPrefix(path, "/v1/messages") {
		return apiAnthropic
	}
	return apiOpenAI
}

// errorBody renders an error in the client's own format.
func errorBody(api apiKind, typ, msg string) any {
	if api == apiAnthropic {
		return map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}}
	}
	return map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": nil}}
}

func writeError(w http.ResponseWriter, api apiKind, code int, typ, msg string) {
	writeJSON(w, code, errorBody(api, typ, msg))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// relay writes one response to the client. For a streaming request it may
// have to commit to "200 OK" and start sending keep-alives before the engine
// answers; after that point a failure can only be reported inside the stream.
//
// The keep-alive goroutine and the request's own goroutine never write at the
// same time: every method that writes calls stop first.
type relay struct {
	w       http.ResponseWriter
	ctx     context.Context // the client's request; done when the client goes away
	api     apiKind
	stream  bool
	started bool   // the 200 and SSE headers have been sent
	halt    func() // ends the running keep-alive goroutine; nil if there is none
}

func (o *relay) flush() {
	if f, ok := o.w.(http.Flusher); ok {
		f.Flush()
	}
}

// keepAlive keeps a streaming client's connection busy until stop is called.
// If nothing has been sent yet it holds the status back for the grace period,
// so an error that comes quickly still reaches the client as a real HTTP error;
// after that it commits to the stream. It does nothing for non-streaming
// requests, which have no way to carry a keep-alive.
func (o *relay) keepAlive(grace, every time.Duration) {
	if !o.stream {
		return
	}
	ping := ": keep-alive\n\n"
	if o.api == apiAnthropic {
		ping = "event: ping\ndata: {\"type\": \"ping\"}\n\n"
	}
	quit, done := make(chan struct{}), make(chan struct{})
	// Waiting for the goroutine makes o.started safe to read afterwards.
	o.halt = func() { close(quit); <-done }
	go func() {
		defer close(done)
		if !o.started {
			t := time.NewTimer(grace)
			defer t.Stop()
			select {
			case <-quit:
				return
			case <-o.ctx.Done():
				return
			case <-t.C:
				o.start()
			}
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-o.ctx.Done():
				return
			case <-t.C:
				io.WriteString(o.w, ping)
				o.flush()
			}
		}
	}()
}

// start commits to a 200 event stream before the engine has answered.
func (o *relay) start() {
	h := o.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // ask reverse proxies not to buffer the stream
	o.w.WriteHeader(http.StatusOK)
	o.flush()
	o.started = true
}

// stop ends the keep-alives, if any are running, and waits until they have.
func (o *relay) stop() {
	if o.halt != nil {
		o.halt()
		o.halt = nil
	}
}

// fail reports an error: as a normal HTTP error if nothing was sent yet,
// otherwise as an error event in the stream's own format. A non-zero retryAfter
// tells the client, in seconds, when to try again.
func (o *relay) fail(code int, typ, msg string, retryAfter int) {
	o.stop()
	if !o.started {
		if retryAfter > 0 {
			o.w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		}
		writeError(o.w, o.api, code, typ, msg)
		return
	}
	raw, _ := json.Marshal(errorBody(o.api, typ, msg))
	if o.api == apiAnthropic {
		io.WriteString(o.w, "event: error\ndata: "+string(raw)+"\n\n")
	} else {
		io.WriteString(o.w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
	}
	o.flush()
}

// copy relays the unit's response to the client unbuffered and closes it.
// Keep-alives go on every interval until the engine's first byte, because an
// engine can send its headers long before it has read a long prompt.
func (o *relay) copy(resp *http.Response, every time.Duration) {
	defer resp.Body.Close()
	o.stop()
	if o.started {
		if resp.StatusCode != http.StatusOK {
			// The 200 is already on the wire; surface the engine's error in-stream.
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			o.fail(resp.StatusCode, "api_error", "engine returned "+resp.Status+": "+strings.TrimSpace(string(raw)), 0)
			return
		}
	} else {
		h := o.w.Header()
		for k, vs := range resp.Header {
			if !hopHeaders[http.CanonicalHeaderKey(k)] {
				h[k] = vs
			}
		}
		o.w.WriteHeader(resp.StatusCode)
		// From here on only an event stream can carry keep-alives or an error.
		o.started = resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	}
	if o.started {
		o.flush()
		o.keepAlive(0, every)
		defer o.stop()
	}
	buf := make([]byte, 32*1024)
	sent := false
	for {
		n, err := resp.Body.Read(buf)
		o.stop()
		if n > 0 {
			if _, werr := o.w.Write(buf[:n]); werr != nil {
				return // the client went away; closing the body cancels the unit's work
			}
			o.flush()
			sent = true
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			o.cutOff(err, sent)
			return
		}
	}
}

// cutOff tells the client that the unit's response broke off part-way, which
// would otherwise look like a complete answer.
func (o *relay) cutOff(err error, sent bool) {
	if o.ctx.Err() != nil {
		return // the client went away, which is what ended the response
	}
	if !o.started {
		// The status is sent and the body is not a stream: dropping the
		// connection is the only way left to signal an incomplete response.
		panic(http.ErrAbortHandler)
	}
	msg := "the unit's response was cut off: " + err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		msg = "the response was cut off: the request reached the unit's time limit"
	}
	if sent {
		io.WriteString(o.w, "\n\n") // close an event that broke off in the middle
	}
	o.fail(http.StatusBadGateway, "api_error", msg, 0)
}
