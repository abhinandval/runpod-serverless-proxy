package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	cached    map[string]string // endpoint id -> repository
	writes    []string          // method and path of everything but GET
	reject    func(method, path string) (status int, detail string)
	override  map[string]any // values used instead of what a create asks for
	stale     []int          // stale workers in each answer; the last one repeats
	next      int
}

func newFake(t *testing.T) *fakeRunPod {
	return &fakeRunPod{t: t, endpoints: map[string]map[string]any{}, secrets: map[string]string{}, cached: map[string]string{}}
}

// graphql plays the cached model calls. Saving loses the CUDA floor, a setting
// that is not among the fields sent back.
func (f *fakeRunPod) graphql(body map[string]any) any {
	if strings.HasPrefix(body["query"].(string), "mutation") {
		input := body["variables"].(map[string]any)["input"].(map[string]any)
		id := input["id"].(string)
		f.writes = append(f.writes, "saveEndpoint "+id)
		delete(f.cached, id)
		refs := []string{}
		for _, r := range input["modelReferences"].([]any) {
			f.cached[id] = "https://huggingface.co/" + r.(string) + ":abc123"
			refs = append(refs, f.cached[id])
		}
		f.endpoints[id]["gpu"].(map[string]any)["minCudaVersion"] = "12.0"
		return map[string]any{"saveEndpoint": map[string]any{"id": id, "modelReferences": refs}}
	}
	list := []any{}
	for id := range f.endpoints {
		e := map[string]any{"id": id}
		if ref := f.cached[id]; ref != "" {
			e["modelReferences"] = []string{ref}
		}
		list = append(list, e)
	}
	return map[string]any{"myself": map[string]any{"endpoints": list}}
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
	if r.URL.Path == "/graphql" {
		answer(200, map[string]any{"data": f.graphql(body)})
		return w.Result(), nil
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
		for k, v := range f.override {
			body[k] = v
		}
		f.endpoints[body["id"].(string)] = body
		answer(201, body)
	case id == "workers":
		workers := []map[string]any{{"id": "fresh", "status": "RUNNING"}}
		for range f.stale[0] {
			workers = append(workers, map[string]any{"id": "old", "status": "THROTTLED", "isStale": true})
		}
		if len(f.stale) > 1 {
			f.stale = f.stale[1:]
		}
		answer(200, map[string]any{"workers": workers})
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
	ep, err := f.client().CreateEndpoint(context.Background(), want.CreateEndpointRequest)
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

func TestStrataReadsPicturesOnTheCPU(t *testing.T) {
	for args, want := range map[string]string{"{}": "cpu", "{vision: gpu}": "gpu", "{vision: false}": "off"} {
		c := parse(t, `units: {s: {engine: strata, engine_version: v1, model: {family: qwen, size: IQ2_XS}, engine_args: `+args+`,
			spec: {gpu: {pools: [AMPERE_24]}, disk_gb: 200}}}`)
		if s, err := desired("s", c.Units["s"], "rsp-", ""); err != nil || s.Env["VISION"] != want {
			t.Errorf("%s: VISION = %q, %v, want %q", args, s.Env["VISION"], err, want)
		}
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

// apply plans and applies against a database that survives between calls.
func apply(t *testing.T, f *fakeRunPod, cfg *config.Config, store *record.Fleet, prune bool) (string, error) {
	t.Helper()
	st := stateOf(t, store)
	p, err := Build(context.Background(), cfg, st, f.client())
	if err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	var log strings.Builder
	a := &Applier{Client: f.client(), Store: store, Prune: prune, Logf: func(s string, v ...any) { fmt.Fprintf(&log, s+"\n", v...) }}
	err = a.Apply(context.Background(), p, cfg.Fleet.HFToken)
	return log.String(), err
}

func openStore(t *testing.T) *record.Fleet {
	t.Helper()
	s, err := record.OpenFleet(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func stateOf(t *testing.T, s *record.Fleet) record.FleetState {
	t.Helper()
	st, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestApplyLifecycle(t *testing.T) {
	f, store := newFake(t), openStore(t)
	f.endpoints["other"] = map[string]any{"id": "other", "name": "rsp-not-ours"}
	c := parse(t, base)
	c.Fleet.HFToken = "hf_1"

	if log, err := apply(t, f, c, store, false); err != nil || !strings.Contains(log, "created endpoint rsp-qwen (ep1)") {
		t.Fatalf("create: %v\n%s", err, log)
	}
	if f.secrets["rsp-hf-token"] != "hf_1" || strings.Contains(fmt.Sprint(f.endpoints["ep1"]), "hf_1") {
		t.Errorf("the token must be in the secret and nowhere else: %v %v", f.secrets, f.endpoints["ep1"])
	}
	st := stateOf(t, store)
	if d := st.Deployments["qwen"]; d.EndpointID != "ep1" || d.Version != 1 || d.Image == "" {
		t.Errorf("recorded %+v", d)
	}
	Resolve(c, st)
	if got := c.Units["qwen"].BaseURL(); got != "https://ep1.api.runpod.ai" {
		t.Errorf("the gateway would use %q", got)
	}

	// Again: nothing to do.
	c = parse(t, base)
	c.Fleet.HFToken = "hf_1"
	p, out := build2(t, f, c, st)
	if p.Pending(true) {
		t.Errorf("a second apply has work to do:\n%s", out)
	}

	// A new token and a new image.
	c = parse(t, strings.Replace(base, "sha-abc", "sha-def", 1))
	c.Fleet.HFToken = "hf_2"
	log, err := apply(t, f, c, store, false)
	if err != nil || fmt.Sprint(f.writes) != "[PATCH /v2/account/secrets/id-rsp-hf-token PATCH /v2/serverless/ep1]" {
		t.Fatalf("update: %v writes %v", err, f.writes)
	}
	if f.secrets["rsp-hf-token"] != "hf_2" || !strings.HasSuffix(f.endpoints["ep1"]["image"].(string), ":sha-def") || !strings.Contains(log, "may still start with the old settings") {
		t.Errorf("after the update: %v %v\n%s", f.secrets, f.endpoints["ep1"], log)
	}

	// The unit goes away: only --prune deletes, and only what we recorded.
	empty := parse(t, "fleet: {}")
	if _, err := apply(t, f, empty, store, false); err != nil || len(f.writes) != 0 {
		t.Errorf("without prune: %v writes %v", err, f.writes)
	}
	if _, err := apply(t, f, empty, store, true); err != nil || fmt.Sprint(f.writes) != "[DELETE /v2/serverless/ep1]" {
		t.Errorf("with prune: %v writes %v", err, f.writes)
	}
	if len(stateOf(t, store).Deployments) != 0 || f.endpoints["other"] == nil {
		t.Errorf("state %+v endpoints %v", stateOf(t, store), f.endpoints)
	}
}

// build2 is build for an account that has been written to before.
func build2(t *testing.T, f *fakeRunPod, c *config.Config, st record.FleetState) (*Plan, string) {
	f.writes = nil
	return build(t, f, c, st)
}

func TestApplyFailures(t *testing.T) {
	c := parse(t, base)
	refuse := func(status int, detail string) func(string, string) (int, string) {
		return func(string, string) (int, string) { return status, detail }
	}
	for name, tc := range map[string]struct {
		status  int
		detail  string
		want    string
		pending bool // the next plan must look for the endpoint by name
	}{
		"flashboot quota": {400, "FlashBoot limit reached for your plan", "set flashboot: off", false},
		"reserved name":   {400, "endpoint template names must be unique", "keeps a deleted endpoint's name for a while", false},
		"no permission":   {403, "forbidden", "management key may not", false},
		"other":           {422, "disk too large", "disk too large", false},
		"unclear":         {502, "bad gateway", "unclear whether the endpoint was created", true},
	} {
		f, store := newFake(t), openStore(t)
		f.reject = refuse(tc.status, tc.detail)
		_, err := apply(t, f, c, store, false)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.detail) {
			t.Errorf("%s: err = %v", name, err)
		}
		if _, left := stateOf(t, store).Deployments["qwen"]; left != tc.pending {
			t.Errorf("%s: recorded = %v, want %v", name, left, tc.pending)
		}
	}
}

func TestApplyRecordsWhatItTakesOver(t *testing.T) {
	f, store := newFake(t), openStore(t)
	c := parse(t, base+"    endpoint_id: ep1\n")
	f.deploy(c, "qwen")
	if _, err := apply(t, f, c, store, false); err != nil || len(f.writes) != 0 {
		t.Errorf("err = %v writes = %v", err, f.writes)
	}
	if d := stateOf(t, store).Deployments["qwen"]; d.EndpointID != "ep1" || d.SpecHash == "" {
		t.Errorf("recorded %+v", d)
	}
}

func TestApplyContinuesPastAFailedUnit(t *testing.T) {
	f, store := newFake(t), openStore(t)
	c := parse(t, base)
	c.Units["another"] = c.Units["qwen"]
	refused := false
	f.reject = func(string, string) (int, string) {
		if !refused {
			refused = true
			return 400, "no"
		}
		return 0, ""
	}
	if _, err := apply(t, f, c, store, false); err == nil || !strings.Contains(err.Error(), "another: ") || len(f.endpoints) != 1 {
		t.Errorf("err = %v endpoints = %v", err, f.endpoints)
	}
}

func TestDeleteLooksAgainFirst(t *testing.T) {
	f, store := newFake(t), openStore(t)
	if _, err := apply(t, f, parse(t, base), store, false); err != nil {
		t.Fatal(err)
	}
	p, err := Build(context.Background(), parse(t, "fleet: {}"), stateOf(t, store), f.client())
	if err != nil {
		t.Fatal(err)
	}
	f.endpoints["ep1"]["name"] = "production" // renamed while we waited for an answer
	a := &Applier{Client: f.client(), Store: store, Prune: true, Logf: t.Logf}
	if err := a.Apply(context.Background(), p, ""); err == nil || f.endpoints["ep1"] == nil {
		t.Errorf("err = %v endpoints = %v", err, f.endpoints)
	}
}

func TestApplyReportsWhatRunPodIgnored(t *testing.T) {
	f, store := newFake(t), openStore(t)
	f.override = map[string]any{"flashboot": "OFF"}
	if _, err := apply(t, f, parse(t, base), store, false); err == nil || !strings.Contains(err.Error(), "still reports other values for flashboot") {
		t.Errorf("err = %v", err)
	}
	if stateOf(t, store).Deployments["qwen"].EndpointID != "ep1" {
		t.Error("the endpoint must be recorded all the same")
	}
}

func TestApplyCachedModel(t *testing.T) {
	f, store := newFake(t), openStore(t)
	cached := strings.NewReplacer("files: [m.gguf]", "files: [m.gguf], cached: true", "pools: [AMPERE_24]", `pools: [AMPERE_24], min_cuda: "12.8"`).Replace(base)
	c := parse(t, cached)
	if _, out := build(t, f, c, record.FleetState{}); !strings.Contains(out, "model.cached                  org/m") {
		t.Errorf("plan:\n%s", out)
	}

	// Setting the cached model loses the CUDA floor, which apply restores.
	if _, err := apply(t, f, c, store, false); err != nil {
		t.Fatal(err)
	}
	if want := "[POST /v2/serverless saveEndpoint ep1 PATCH /v2/serverless/ep1]"; fmt.Sprint(f.writes) != want {
		t.Errorf("writes = %v, want %s", f.writes, want)
	}
	if got := f.endpoints["ep1"]["gpu"].(map[string]any)["minCudaVersion"]; got != "12.8" || f.cached["ep1"] == "" {
		t.Errorf("min cuda %v, cached %v", got, f.cached)
	}
	// The pinned revision RunPod adds is not a difference.
	if p, out := build2(t, f, c, stateOf(t, store)); p.Steps[0].Action != Keep || p.Pending(true) {
		t.Errorf("plan after applying:\n%s", out)
	}

	// Another repository, then none.
	moved := parse(t, strings.Replace(cached, "org/m", "org/other", 1))
	if _, err := apply(t, f, moved, store, false); err != nil || !strings.Contains(f.cached["ep1"], "org/other") {
		t.Errorf("err = %v cached = %v", err, f.cached)
	}
	plain := parse(t, strings.NewReplacer("org/m", "org/other", ", cached: true", "").Replace(cached))
	if _, out := build2(t, f, plain, stateOf(t, store)); !strings.Contains(out, "model.cached  org/other -> (removed)") {
		t.Errorf("plan:\n%s", out)
	}
	if _, err := apply(t, f, plain, store, false); err != nil || len(f.cached) != 0 || strings.HasPrefix(f.writes[0], "PATCH") {
		t.Errorf("err = %v cached = %v writes = %v", err, f.cached, f.writes)
	}
}

func TestWaitForOldWorkers(t *testing.T) {
	f := newFake(t)
	var log strings.Builder
	a := &Applier{Client: f.client(), Logf: func(s string, v ...any) { fmt.Fprintf(&log, s+"\n", v...) }}
	p := &Plan{Steps: []Step{{Unit: "qwen", EndpointID: "ep1", Action: Update}, {Unit: "gone", EndpointID: "ep2", Action: Delete}}}

	f.stale = []int{0, 2, 2, 1, 0, 0} // the first answer comes before RunPod marks them
	if err := a.Wait(context.Background(), p, time.Millisecond, time.Minute); err != nil {
		t.Fatal(err)
	}
	want := "qwen: 2 of 3 workers still have old settings\nqwen: 1 of 2 workers still have old settings\nqwen: no worker has old settings\n"
	if log.String() != want {
		t.Errorf("log:\n%swant:\n%s", log.String(), want)
	}

	f.stale = []int{1}
	if err := a.Wait(context.Background(), p, time.Millisecond, 30*time.Millisecond); err == nil || !strings.Contains(err.Error(), "gave up after 30ms") {
		t.Errorf("err = %v", err)
	}
}
