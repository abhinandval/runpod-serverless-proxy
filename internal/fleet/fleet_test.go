package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

const base = `
fleet: {name_prefix: rsp-}
units:
  qwen:
    engine: llama.cpp
    engine_version: sha-abc
    model: {repo: org/m, files: [m.gguf]}
    engine_args: {ctx_size: 16384, parallel: 2, mmap: false}
    spec:
      gpu: {pools: [AMPERE_24], exclude_types: ["NVIDIA L4"]}
      disk_gb: 40
      flashboot: on
    scaling: {concurrency_per_worker: 2}
`

func parse(t *testing.T, text string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(text), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fakeRunPod is an account in memory. Like RunPod, it adds defaults to what it
// was sent and insists on unique names.
type fakeRunPod struct {
	t         *testing.T
	endpoints map[string]map[string]any
	secrets   map[string]string // name -> value
	writes    []string          // method and path of everything but GET
	reject    func(method, path string) (status int, detail string)
	next      int
}

func newFake(t *testing.T) *fakeRunPod {
	return &fakeRunPod{t: t, endpoints: map[string]map[string]any{}, secrets: map[string]string{}}
}

func (f *fakeRunPod) client() *manage.Client {
	c := manage.New("mk")
	c.BaseURL, c.HTTP = "https://runpod.test", &http.Client{Transport: f}
	return c
}

func (f *fakeRunPod) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	var body map[string]any
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	answer := func(status int, v any) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+r.URL.Path)
		if f.reject != nil {
			if status, detail := f.reject(r.Method, r.URL.Path); status != 0 {
				answer(status, map[string]any{"title": "Bad Request", "detail": detail})
				return w.Result(), nil
			}
		}
	}
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	switch path := r.URL.Path; {
	case path == "/v2/catalog/gpus":
		io.WriteString(w, `{"gpus":[
			{"id":"NVIDIA L4","pool":"AMPERE_24","price":{"serverless":0.75},"availability":"NONE"},
			{"id":"NVIDIA RTX A5000","pool":"AMPERE_24","price":{"serverless":0.75},"availability":"HIGH"},
			{"id":"NVIDIA GeForce RTX 4090","pool":"ADA_24","price":{"serverless":1.34},"availability":"HIGH"},
			{"id":"Tesla V100","pool":null,"price":{"serverless":null}}]}`)
	case path == "/v2/account/secrets" && r.Method == http.MethodGet:
		list := []any{}
		for name := range f.secrets {
			list = append(list, map[string]any{"id": "id-" + name, "name": name})
		}
		answer(200, map[string]any{"secrets": list})
	case path == "/v2/account/secrets":
		name := body["name"].(string)
		f.secrets[name] = body["value"].(string)
		answer(201, map[string]any{"id": "id-" + name, "name": name})
	case strings.HasPrefix(path, "/v2/account/secrets/"):
		f.secrets[strings.TrimPrefix(id, "id-")] = body["value"].(string)
		answer(200, map[string]any{"id": id})
	case path == "/v2/serverless" && r.Method == http.MethodGet:
		list := []any{}
		for _, id := range sortedKeys(f.endpoints) {
			list = append(list, f.endpoints[id])
		}
		answer(200, map[string]any{"endpoints": list, "pagination": map[string]any{}})
	case path == "/v2/serverless":
		f.next++
		body["id"], body["version"] = fmt.Sprintf("ep%d", f.next), 1
		if gpu, ok := body["gpu"].(map[string]any); ok && gpu["minCudaVersion"] == nil {
			gpu["minCudaVersion"] = "12.0"
		}
		f.endpoints[body["id"].(string)] = body
		answer(201, body)
	case f.endpoints[id] == nil:
		answer(404, map[string]any{"title": "Not Found", "detail": "endpoint not found"})
	case r.Method == http.MethodPatch:
		for k, v := range body {
			f.endpoints[id][k] = v
		}
		f.endpoints[id]["version"] = 2
		answer(200, f.endpoints[id])
	case r.Method == http.MethodDelete:
		delete(f.endpoints, id)
		w.WriteHeader(204)
	default:
		answer(200, f.endpoints[id])
	}
	return w.Result(), nil
}

// deploy puts the unit's endpoint on the account the way an apply would.
func (f *fakeRunPod) deploy(cfg *config.Config, unit string) manage.Endpoint {
	f.t.Helper()
	want, err := desired(unit, cfg.Units[unit], "rsp-", "")
	if err != nil {
		f.t.Fatal(err)
	}
	ep, err := f.client().CreateEndpoint(context.Background(), want)
	if err != nil {
		f.t.Fatal(err)
	}
	f.writes = nil
	return *ep
}

func recorded(unit, name, id string) record.FleetState {
	return record.FleetState{Deployments: map[string]record.Deployment{unit: {Unit: unit, EndpointName: name, EndpointID: id}}}
}

func build(t *testing.T, f *fakeRunPod, cfg *config.Config, st record.FleetState) (*Plan, string) {
	t.Helper()
	p, err := Build(context.Background(), cfg, st, f.client())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.writes) > 0 {
		t.Fatalf("planning wrote to RunPod: %v", f.writes)
	}
	var out strings.Builder
	p.Print(&out, false)
	return p, out.String()
}

func TestDesiredEndpoint(t *testing.T) {
	c := parse(t, base+`
    timeouts: {cold_start: 20m, idle: 90s}
  strata:
    engine: strata
    engine_version: sha-abc
    model: {family: qwen, size: IQ2_XS}
    engine_args: {context: 32768, vision: true}
    spec: {gpu: {pools: [AMPERE_24]}, disk_gb: 200}
`)
	q, err := desired("qwen", c.Units["qwen"], "rsp-", "rsp-hf-token")
	if err != nil {
		t.Fatal(err)
	}
	if q.Name != "rsp-qwen" || q.Image != "ghcr.io/abhinandval/runpod-serverless-proxy/llamacpp:sha-abc" || q.Type != manage.TypeLoadBalancer ||
		q.Flashboot != "FLASHBOOT" || q.Scaling.RequestCount != 2 || q.Timeout != 300000 || q.GPU.Count != 1 ||
		*q.Workers.Min != 0 || *q.Workers.Max != 1 || *q.Workers.IdleTimeout != 90 || *q.Workers.InitTimeout != 1200 {
		t.Errorf("request = %+v workers = %+v", q, q.Workers)
	}
	for k, want := range map[string]string{
		"HF_TOKEN":                 "{{ RUNPOD_SECRET_rsp-hf-token }}",
		"AGENT_FILES":              `[{"role":"model","repo":"org/m","file":"m.gguf"}]`,
		"AGENT_ENGINE_ARGS":        `["--n-gpu-layers","99","--ctx-size","16384","--no-mmap","--parallel","2"]`,
		"AGENT_MODEL_NAME":         "qwen",
		"AGENT_COLD_START_SECONDS": "1200",
		"PORT":                     "8080",
	} {
		if q.Env[k] != want {
			t.Errorf("%s = %q, want %q", k, q.Env[k], want)
		}
	}
	s, err := desired("strata", c.Units["strata"], "rsp-", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Env["FAMILY"] != "qwen" || s.Env["MODEL"] != "IQ2_XS" || s.Env["CONTEXT"] != "32768" || s.Env["VISION"] != "on" ||
		s.GPU.MinCudaVersion != "13.0" || s.Flashboot != "OFF" || *s.Workers.IdleTimeout != 900 ||
		!strings.Contains(s.Env["AGENT_FILES"], "IQ2_XS/Qwen3.8-Flash-Next-GSQ-RCO-IQ2_XS-00002-of-00002.gguf") {
		t.Errorf("strata env = %v gpu = %+v", s.Env, s.GPU)
	}
	if _, ok := s.Env["HF_TOKEN"]; ok {
		t.Error("HF_TOKEN set without a secret")
	}
}

func TestPlanCreatesThenSettles(t *testing.T) {
	f, c := newFake(t), parse(t, base)
	p, out := build(t, f, c, record.FleetState{})
	if p.Steps[0].Action != Create || !strings.Contains(out, "+ qwen: create endpoint rsp-qwen") || !strings.Contains(out, "runs on NVIDIA RTX A5000; at most $0.75 an hour") {
		t.Errorf("plan:\n%s", out)
	}
	ep := f.deploy(c, "qwen")
	// Defaults RunPod filled in are not differences.
	if p, out = build(t, f, c, recorded("qwen", "rsp-qwen", ep.ID)); p.Steps[0].Action != Keep || len(p.Steps[0].Changes) != 0 {
		t.Errorf("plan after creating:\n%s", out)
	}
}

func TestPlanShowsDifferences(t *testing.T) {
	f, c := newFake(t), parse(t, base)
	ep := f.deploy(c, "qwen")
	live := f.endpoints[ep.ID]
	live["env"].(map[string]any)["AGENT_MODEL_NAME"] = "other"
	live["env"].(map[string]any)["HF_TOKEN"] = "hf_very_secret"
	live["env"].(map[string]any)["ADDED_BY_HAND"] = "also private"
	live["gpu"] = map[string]any{"pools": []string{"AMPERE_24"}, "count": 1, "minCudaVersion": "12.8"}
	live["workers"].(map[string]any)["max"] = 3

	p, out := build(t, f, c, recorded("qwen", "rsp-qwen", ep.ID))
	for _, want := range []string{
		"~ qwen: update endpoint rsp-qwen (ep1)",
		"env.AGENT_MODEL_NAME  other -> qwen",
		"env.HF_TOKEN          (hidden value) -> (removed)",
		"gpu.exclude_types     (not set) -> NVIDIA L4",
		"gpu.min_cuda          12.8 -> (removed)",
		"workers.max           3 -> 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret") || strings.Contains(out, "private") {
		t.Errorf("a secret value was printed:\n%s", out)
	}
	patch := p.Steps[0].patch
	if len(patch.Env) != len(p.Steps[0].want.Env) || patch.GPU == nil || patch.GPU.MinCudaVersion != "" || len(patch.GPU.ExcludedTypes) != 1 || patch.Image != "" || patch.Scaling != nil {
		t.Errorf("patch = %+v gpu = %+v", patch, patch.GPU)
	}
}

func TestPlanTouchesOnlyWhatIsOurs(t *testing.T) {
	c := parse(t, base)
	setup := func() (*fakeRunPod, string) {
		f := newFake(t)
		return f, f.deploy(c, "qwen").ID
	}
	first := func(p *Plan) Step { return p.Steps[0] }

	t.Run("same name but not recorded", func(t *testing.T) {
		f, _ := setup()
		p, out := build(t, f, c, record.FleetState{})
		if first(p).Action != Blocked || !strings.Contains(out, "set endpoint_id: ep1") {
			t.Errorf("plan:\n%s", out)
		}
	})
	t.Run("handed over with endpoint_id", func(t *testing.T) {
		f, _ := setup()
		p, out := build(t, f, parse(t, base+"    endpoint_id: ep1\n"), record.FleetState{})
		if s := first(p); s.Action != Keep || !s.record {
			t.Errorf("plan:\n%s", out)
		}
	})
	t.Run("endpoint_id of something else", func(t *testing.T) {
		f, id := setup()
		f.endpoints[id]["name"] = "production"
		if p, out := build(t, f, parse(t, base+"    endpoint_id: ep1\n"), record.FleetState{}); first(p).Action != Blocked {
			t.Errorf("plan:\n%s", out)
		}
	})
	t.Run("recorded but renamed", func(t *testing.T) {
		f, id := setup()
		f.endpoints[id]["name"] = "production"
		if p, out := build(t, f, c, recorded("qwen", "rsp-qwen", id)); first(p).Action != Blocked {
			t.Errorf("plan:\n%s", out)
		}
		if p, out := build(t, f, parse(t, "fleet: {}"), recorded("qwen", "rsp-qwen", id)); first(p).Action != Blocked {
			t.Errorf("leftover plan:\n%s", out)
		}
	})
	t.Run("creation was cut off", func(t *testing.T) {
		f, id := setup()
		if p, out := build(t, f, c, recorded("qwen", "rsp-qwen", "")); first(p).Action != Keep || first(p).EndpointID != id || !first(p).record {
			t.Errorf("plan:\n%s", out)
		}
	})
	t.Run("recorded endpoint is gone", func(t *testing.T) {
		if p, out := build(t, newFake(t), c, recorded("qwen", "rsp-qwen", "old")); first(p).Action != Create || !strings.Contains(out, "endpoint old from the last apply is gone") {
			t.Errorf("plan:\n%s", out)
		}
	})
	t.Run("unit removed", func(t *testing.T) {
		f, id := setup()
		f.endpoints["x"] = map[string]any{"id": "x", "name": "rsp-spike-1"}
		f.endpoints["y"] = map[string]any{"id": "y", "name": "unrelated"}
		p, out := build(t, f, parse(t, "fleet: {}"), recorded("qwen", "rsp-qwen", id))
		if len(p.Steps) != 1 || first(p).Action != Delete || !strings.Contains(out, "needs --prune") {
			t.Errorf("plan:\n%s", out)
		}
		if len(p.Strangers) != 1 || p.Strangers[0].ID != "x" {
			t.Errorf("strangers = %+v", p.Strangers)
		}
		if p, _ := build(t, newFake(t), parse(t, "fleet: {}"), recorded("qwen", "rsp-qwen", id)); first(p).Action != Forget {
			t.Errorf("already deleted: %+v", p.Steps)
		}
	})
	t.Run("deployed by hand", func(t *testing.T) {
		f, _ := setup()
		if p, _ := build(t, f, parse(t, "units: {u: {engine: llama.cpp, endpoint_id: abc}}"), record.FleetState{}); first(p).Action != Skip {
			t.Errorf("steps = %+v", p.Steps)
		}
	})
	t.Run("immutable", func(t *testing.T) {
		f, id := setup()
		f.endpoints[id]["type"] = "QUEUE"
		if _, out := build(t, f, c, recorded("qwen", "rsp-qwen", id)); !strings.Contains(out, "of type QUEUE and RunPod cannot change that") {
			t.Errorf("plan:\n%s", out)
		}
		f.endpoints[id]["type"] = "LOAD_BALANCER"
		f.endpoints[id]["gpu"] = nil
		if _, out := build(t, f, c, recorded("qwen", "rsp-qwen", id)); !strings.Contains(out, "runs on CPU") {
			t.Errorf("plan:\n%s", out)
		}
	})
}

func TestPlanExplainsMistakes(t *testing.T) {
	for name, tc := range map[string]struct{ old, new, want string }{
		"no version":      {"engine_version: sha-abc", "engine_version: ''", "engine_version is missing"},
		"moving version":  {"sha-abc", "latest", "can change without a trace"},
		"unknown pool":    {"[AMPERE_24]", "[AMPERE_25]", `no pool "AMPERE_25", only ADA_24, AMPERE_24`},
		"wrong exclusion": {"NVIDIA L4", "NVIDIA L40", "not in the chosen pools, which have NVIDIA L4, NVIDIA RTX A5000"},
		"nothing left":    {`["NVIDIA L4"]`, `["NVIDIA L4", "NVIDIA RTX A5000"]`, "leaves no GPU type"},
		"no disk":         {"disk_gb: 40", "disk_gb: 0", "disk_gb is missing"},
		"no files":        {"files: [m.gguf]", "files: []", "model.files are needed"},
		"short flag":      {"ctx_size:", "-c:", "long name with underscores"},
		"reserved flag":   {"ctx_size:", "port:", "set from the rest of the unit"},
		"workers":         {"concurrency_per_worker: 2", "min_workers: 3, max_workers: 1", "do not fit together"},
	} {
		text := strings.Replace(base, tc.old, tc.new, 1)
		if text == base {
			t.Fatalf("%s: nothing replaced", name)
		}
		if p, out := build(t, newFake(t), parse(t, text), record.FleetState{}); p.Count(Blocked) != 1 || !strings.Contains(out, tc.want) {
			t.Errorf("%s: want %q in:\n%s", name, tc.want, out)
		}
	}
}

func TestPlanForTheHuggingFaceSecret(t *testing.T) {
	c := parse(t, base)
	c.Fleet.HFToken = "hf_1"
	f := newFake(t)
	ours := func(fingerprint string) record.FleetState {
		return record.FleetState{Secrets: map[string]record.FleetSecret{"rsp-hf-token": {Name: "rsp-hf-token", ID: "id-rsp-hf-token", Fingerprint: fingerprint}}}
	}
	p, out := build(t, f, c, record.FleetState{})
	if p.Secret.Action != Create || strings.Contains(out, "hf_1") || !strings.Contains(out, "{{ RUNPOD_SECRET_rsp-hf-token }}") {
		t.Errorf("plan:\n%s", out)
	}
	f.secrets["rsp-hf-token"] = "?"
	if p, _ := build(t, f, c, ours(hashOf("hf_1"))); p.Secret.Action != Keep || p.Secret.Note != "" {
		t.Errorf("unchanged: %+v", p.Secret)
	}
	if p, _ := build(t, f, c, ours(hashOf("hf_0"))); p.Secret.Action != Update {
		t.Errorf("changed: %+v", p.Secret)
	}
	if p, _ := build(t, f, c, record.FleetState{}); p.Secret.Action != Keep || p.Secret.Note == "" {
		t.Errorf("somebody else's: %+v", p.Secret)
	}
}
