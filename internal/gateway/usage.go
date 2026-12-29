package gateway

import (
	"bytes"
	"encoding/json"

	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
)

// maxHeld bounds how much of a response is held in memory to find its usage.
const maxHeld = 8 << 20

// askForUsage makes an OpenAI stream report token usage, which engines leave
// out unless asked. It returns true if the client did not ask itself, so the
// extra chunk must be taken out again.
func askForUsage(path string, fields map[string]json.RawMessage) (strip bool) {
	if path != "/v1/chat/completions" && path != "/v1/completions" {
		return false
	}
	opts := map[string]json.RawMessage{}
	if raw, ok := fields["stream_options"]; ok {
		if json.Unmarshal(raw, &opts) != nil {
			return false // malformed: the engine should be the one to say so
		}
		if opts == nil { // an explicit null
			opts = map[string]json.RawMessage{}
		}
	}
	var asked bool
	json.Unmarshal(opts["include_usage"], &asked)
	if asked {
		return false
	}
	opts["include_usage"] = json.RawMessage("true")
	fields["stream_options"], _ = json.Marshal(opts)
	return true
}

// usage is the token count object of every API format we relay. A later
// object replaces only the fields it carries: Anthropic streams spread theirs
// over two events.
type usage struct {
	PromptTokens     *int64 `json:"prompt_tokens"` // OpenAI chat, completions, embeddings
	CompletionTokens *int64 `json:"completion_tokens"`
	InputTokens      *int64 `json:"input_tokens"` // Anthropic and OpenAI responses
	OutputTokens     *int64 `json:"output_tokens"`
	CacheRead        *int64 `json:"cache_read_input_tokens"` // Anthropic: not part of input_tokens
	CacheCreation    *int64 `json:"cache_creation_input_tokens"`
	PromptDetails    struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// usageTap watches a response on its way to the client. It collects the token
// counts, notices when a stream has said everything, and can take out the
// usage chunk the client did not ask for.
type usageTap struct {
	sse   bool
	strip bool // hold events back until complete, and drop the usage-only one
	buf   []byte
	over  bool // the body outgrew maxHeld, so its usage is not known
	u     usage
	ended bool // the stream's own end marker was seen
}

// feed takes the next bytes of the response and returns those to relay now.
func (t *usageTap) feed(p []byte) []byte {
	if !t.sse {
		if !t.over && len(t.buf)+len(p) <= maxHeld {
			t.buf = append(t.buf, p...)
		} else {
			t.over, t.buf = true, nil
		}
		return p
	}
	out := p
	if t.strip {
		out = nil
	}
	t.buf = append(t.buf, p...)
	for {
		n := eventLen(t.buf)
		if n == 0 {
			break
		}
		if usageOnly := t.inspect(t.buf[:n]); t.strip && !usageOnly {
			out = append(out, t.buf[:n]...)
		}
		t.buf = t.buf[n:]
	}
	if len(t.buf) > maxHeld {
		if t.strip {
			out = append(out, t.buf...)
		}
		t.buf = nil
	}
	return out
}

// rest is called once at the end of the response and returns held-back bytes.
func (t *usageTap) rest() []byte {
	tail := t.buf
	t.buf = nil
	if !t.sse {
		t.parse(tail)
		return nil
	}
	if usageOnly := t.inspect(tail); !t.strip || usageOnly {
		return nil
	}
	return tail
}

// eventLen is the length of the first complete event in b with its blank
// line, or 0 if there is none yet.
func eventLen(b []byte) int {
	n := 0
	if i := bytes.Index(b, []byte("\n\n")); i >= 0 {
		n = i + 2
	}
	if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 && (n == 0 || i+4 < n) {
		n = i + 4
	}
	return n
}

// inspect reads one event and reports whether it carries nothing but usage.
func (t *usageTap) inspect(event []byte) (usageOnly bool) {
	for _, line := range bytes.Split(event, []byte("\n")) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if bytes.Equal(data, []byte("[DONE]")) {
			t.ended = true
			continue
		}
		// Most events are single tokens; decode only those that can matter.
		// Inside a JSON string the quotes are escaped, so text cannot match.
		if bytes.Contains(data, []byte(`"usage"`)) || bytes.Contains(data, []byte(`"message_stop"`)) || bytes.Contains(data, []byte(`"response.completed"`)) {
			usageOnly = t.parse(data)
		}
	}
	return usageOnly
}

func (t *usageTap) parse(doc []byte) (usageOnly bool) {
	var d struct {
		Type    string             `json:"type"`
		Choices *[]json.RawMessage `json:"choices"`
		Usage   json.RawMessage    `json:"usage"`
		Message struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"message"` // Anthropic message_start
		Response struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"response"` // OpenAI response.completed
	}
	if json.Unmarshal(doc, &d) != nil {
		return false
	}
	if d.Type == "message_stop" || d.Type == "response.completed" {
		t.ended = true
	}
	found := false
	for _, raw := range []json.RawMessage{d.Message.Usage, d.Response.Usage, d.Usage} {
		if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) && json.Unmarshal(raw, &t.u) == nil {
			found = true
		}
	}
	return found && d.Choices != nil && len(*d.Choices) == 0
}

// fill writes the counts into the request's record.
func (t *usageTap) fill(r *record.Request) {
	u := t.u
	if u.PromptTokens != nil || u.CompletionTokens != nil {
		r.InputTokens, r.OutputTokens, r.CachedInputTokens = u.PromptTokens, u.CompletionTokens, u.PromptDetails.Cached
		return
	}
	r.InputTokens, r.OutputTokens, r.CachedInputTokens = u.InputTokens, u.OutputTokens, u.InputDetails.Cached
	if u.CacheRead != nil || u.CacheCreation != nil {
		// Anthropic counts cached tokens apart; record the whole prompt.
		total := deref(u.InputTokens) + deref(u.CacheRead) + deref(u.CacheCreation)
		r.InputTokens, r.CachedInputTokens = &total, u.CacheRead
	}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
