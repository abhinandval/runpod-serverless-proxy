// Package fleet compares the units in the configuration with the endpoints on
// the RunPod account and makes the account match. It only ever changes
// endpoints it owns: the name starts with the fleet's prefix and the id is
// recorded in the gateway's database.
package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abhinandval/runpod-serverless-proxy/internal/agent"
	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

const (
	defaultPrefix = "rsp-"
	imageBase     = "ghcr.io/abhinandval/runpod-serverless-proxy/"
	agentPort     = "8080"

	// RunPod replaces a worker that is not up within its init timeout. The
	// agent answers as soon as the container runs and enforces the cold-start
	// limit itself, so this only has to cover pulling the image.
	minInitTimeout = 15 * time.Minute
	maxInitTimeout = 4 * time.Hour // RunPod's limit
	maxIdleTimeout = time.Hour     // RunPod's limit
)

// Our image for each engine.
var images = map[string]string{"llama.cpp": "llamacpp", "strata": "strata"}

var (
	prefixForm = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)
	tagForm    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	cudaForm   = regexp.MustCompile(`^\d+\.\d+$`)
	argForm    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// target is what a unit's endpoint should be.
type target struct {
	manage.CreateEndpointRequest
	// Cached is the repository RunPod keeps on its hosts. It is apart from the
	// request because only RunPod's GraphQL API can set it.
	Cached string `json:"cached,omitempty"`
}

// desired returns the endpoint a unit should have. hfSecret names the account
// secret holding the Hugging Face token; empty means there is none.
func desired(unit string, u config.Unit, prefix, hfSecret string) (target, error) {
	var none target
	image, ok := images[u.Engine]
	if !ok {
		return none, fmt.Errorf("engine %q has no image", u.Engine)
	}
	switch {
	case u.EngineVersion == "":
		return none, errors.New("engine_version is missing: set the tag of our " + image + " image")
	case u.EngineVersion == "latest":
		return none, errors.New(`engine_version "latest" can change without a trace: use a fixed tag such as sha-46d8def`)
	case !tagForm.MatchString(u.EngineVersion):
		return none, fmt.Errorf("engine_version %q is not an image tag", u.EngineVersion)
	}

	env := map[string]string{
		"PORT": agentPort, "PORT_HEALTH": agentPort,
		"AGENT_COLD_START_SECONDS": strconv.Itoa(seconds(u.Timeouts.ColdStart)),
	}
	if hfSecret != "" {
		env["HF_TOKEN"] = manage.SecretRef(hfSecret)
	}
	var repo string
	var err error
	if u.Engine == "strata" {
		repo, err = strataEnv(u, env)
	} else {
		repo, err = llamaEnv(unit, u, env)
	}
	if err != nil {
		return none, err
	}

	gpu, err := gpuConfig(u)
	if err != nil {
		return none, err
	}
	if u.Spec.DiskGB < 1 {
		return none, errors.New("spec.disk_gb is missing: it must hold the downloaded model")
	}
	workers, concurrency, err := scaling(u)
	if err != nil {
		return none, err
	}
	flashboot := string(u.Spec.FlashBoot)
	if flashboot == "" {
		flashboot = "OFF"
	}
	if !u.Model.Cached {
		repo = ""
	}
	return target{Cached: repo, CreateEndpointRequest: manage.CreateEndpointRequest{
		Container: manage.Container{
			Image: imageBase + image + ":" + u.EngineVersion,
			Disk:  u.Spec.DiskGB, Env: env, Ports: []string{agentPort + "/http"},
		},
		Name: prefix + unit, Type: manage.TypeLoadBalancer,
		GPU: gpu, Workers: workers,
		Scaling:   manage.Scaling{Type: manage.ScalingRequestCount, RequestCount: concurrency},
		Timeout:   int(time.Duration(u.Timeouts.Request).Milliseconds()),
		Flashboot: flashboot,
	}}, nil
}

func seconds(d config.Duration) int { return int(time.Duration(d).Seconds()) }

func gpuConfig(u config.Unit) (*manage.GPUConfig, error) {
	g := u.Spec.GPU
	if len(g.Pools) == 0 {
		return nil, errors.New("spec.gpu.pools is missing: name at least one GPU pool")
	}
	if g.Count == 0 {
		g.Count = 1
	}
	if g.Count < 0 {
		return nil, fmt.Errorf("spec.gpu.count is %d", g.Count)
	}
	if g.MinCUDA == "" && u.Engine == "strata" {
		g.MinCUDA = "13.0" // our Strata image is built for CUDA 13
	}
	if g.MinCUDA != "" && !cudaForm.MatchString(g.MinCUDA) {
		return nil, fmt.Errorf(`spec.gpu.min_cuda is %q, want a form like "13.0"`, g.MinCUDA)
	}
	return &manage.GPUConfig{Pools: g.Pools, ExcludedTypes: g.ExcludeTypes, Count: g.Count, MinCudaVersion: g.MinCUDA}, nil
}

func scaling(u config.Unit) (*manage.Workers, int, error) {
	or := func(p *int, def int) int {
		if p != nil {
			return *p
		}
		return def
	}
	low := or(u.Scaling.MinWorkers, 0)
	high := or(u.Scaling.MaxWorkers, max(low, 1))
	concurrency := or(u.Scaling.ConcurrencyPerWorker, 1)
	idle := seconds(u.Timeouts.Idle)
	switch {
	case low < 0 || high < low:
		return nil, 0, fmt.Errorf("scaling: min_workers %d and max_workers %d do not fit together", low, high)
	case concurrency < 1:
		return nil, 0, errors.New("scaling.concurrency_per_worker must be at least 1")
	case idle < 1 || idle > int(maxIdleTimeout.Seconds()):
		return nil, 0, errors.New("timeouts.idle must be between 1s and 1h, RunPod's limits")
	case u.Timeouts.ColdStart < config.Duration(time.Second) || u.Timeouts.ColdStart > config.Duration(maxInitTimeout):
		return nil, 0, errors.New("timeouts.cold_start must be between 1s and 4h, RunPod's limit")
	case u.Timeouts.Request < config.Duration(time.Second):
		return nil, 0, errors.New("timeouts.request must be at least 1s")
	}
	start := max(seconds(u.Timeouts.ColdStart), int(minInitTimeout.Seconds()))
	return &manage.Workers{Min: &low, Max: &high, IdleTimeout: &idle, InitTimeout: &start}, concurrency, nil
}

// files lists the unit's downloads in the form the agent reads. Projector and
// draft files come from the model's repository unless they name another.
func files(m config.UnitModel) ([]agent.File, error) {
	if m.Source != "" && m.Source != "huggingface" {
		return nil, fmt.Errorf("model.source %q is not supported, only huggingface", m.Source)
	}
	if m.Repo == "" || len(m.Files) == 0 {
		return nil, errors.New("model.repo and model.files are needed")
	}
	var out []agent.File
	for _, f := range m.Files {
		out = append(out, agent.File{Role: agent.RoleModel, Repo: m.Repo, File: f})
	}
	extra := func(role agent.Role, repo, file string) {
		if repo == "" {
			repo = m.Repo
		}
		out = append(out, agent.File{Role: role, Repo: repo, File: file})
	}
	if p := m.Projector; p != nil {
		if p.File == "" {
			return nil, errors.New("model.projector.file is missing")
		}
		extra(agent.RoleProjector, p.Repo, p.File)
	}
	if d := m.Draft; d != nil {
		if d.File == "" && (d.Repo != "" || d.SpecType == "") {
			return nil, errors.New("model.draft needs a file, or only a spec_type")
		}
		if d.File != "" {
			extra(agent.RoleDraft, d.Repo, d.File)
		}
	}
	return out, nil
}

func setJSON(env map[string]string, key string, v any) error {
	raw, err := json.Marshal(v)
	if err == nil {
		env[key] = string(raw)
	}
	return err
}

// Flags the agent passes to llama-server itself.
var llamaReserved = map[string]bool{"host": true, "port": true, "model": true, "alias": true, "mmproj": true, "api_key": true,
	"spec_type": true, "spec_draft_model": true}

// llamaEnv adds the engine's settings to env and returns the model's repository.
func llamaEnv(unit string, u config.Unit, env map[string]string) (repo string, err error) {
	if u.Model.Family != "" || u.Model.Size != "" {
		return "", errors.New("model.family and model.size are for strata; llama.cpp needs model.repo and model.files")
	}
	list, err := files(u.Model)
	if err != nil {
		return "", err
	}
	if err := setJSON(env, "AGENT_FILES", list); err != nil {
		return "", err
	}
	env["AGENT_MODEL_NAME"] = unit
	if d := u.Model.Draft; d != nil && d.SpecType != "" {
		env["AGENT_SPEC_TYPE"] = d.SpecType
	}

	args := []string{}
	if u.EngineArgs["n_gpu_layers"] == nil && u.EngineArgs["gpu_layers"] == nil {
		args = append(args, "--n-gpu-layers", "99") // all of them: a slow, half-offloaded start is never wanted here
	}
	for _, k := range sortedKeys(u.EngineArgs) {
		if !argForm.MatchString(k) {
			return "", fmt.Errorf("engine_args.%s: write the flag's long name with underscores, like ctx_size", k)
		}
		if llamaReserved[k] {
			return "", fmt.Errorf("engine_args.%s is set from the rest of the unit", k)
		}
		flag := strings.ReplaceAll(k, "_", "-")
		if on, ok := u.EngineArgs[k].(bool); ok {
			if !on {
				flag = "no-" + flag
			}
			args = append(args, "--"+flag)
			continue
		}
		v, err := scalar(u.EngineArgs[k])
		if err != nil {
			return "", fmt.Errorf("engine_args.%s: %w", k, err)
		}
		args = append(args, "--"+flag, v)
	}
	return u.Model.Repo, setJSON(env, "AGENT_ENGINE_ARGS", args)
}

// The published Qwen files: every size is two shards in a folder of its own.
const (
	strataRepo  = "ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF"
	strataShard = "%[1]s/Qwen3.8-Flash-Next-GSQ-RCO-%[1]s-%05[2]d-of-00002.gguf"
)

// strataEnv adds the engine's settings to env and returns the model's repository.
func strataEnv(u config.Unit, env map[string]string) (repo string, err error) {
	m := u.Model
	if m.Family == "" || m.Size == "" {
		return "", errors.New("strata needs model.family and model.size, for example qwen and IQ2_XS")
	}
	if m.Draft != nil {
		return "", errors.New("model.draft: strata's draft layer is part of its image, remove it")
	}
	if len(m.Files) == 0 {
		if m.Family != "qwen" {
			return "", fmt.Errorf("model.repo and model.files are needed for strata family %q", m.Family)
		}
		if m.Repo == "" {
			m.Repo = strataRepo
		}
		m.Files = []string{fmt.Sprintf(strataShard, m.Size, 1), fmt.Sprintf(strataShard, m.Size, 2)}
	}
	list, err := files(m)
	if err != nil {
		return "", err
	}
	if err := setJSON(env, "AGENT_FILES", list); err != nil {
		return "", err
	}
	settings := map[string]string{}
	if m.Family == "qwen" {
		// Read pictures on the CPU: on a 24 GB card Strata would keep about
		// 1.4 GB of GPU memory for it, which the model and context can use.
		settings["VISION"] = "cpu"
	}
	for _, k := range sortedKeys(u.EngineArgs) {
		name := strings.ToUpper(k)
		_, taken := env[name]
		switch {
		case !argForm.MatchString(k):
			return "", fmt.Errorf("engine_args.%s: write Strata's setting in lower case, like context", k)
		case taken, strings.HasPrefix(name, "AGENT_"), name == "FAMILY", name == "MODEL", name == "MODEL_PATH", name == "API_KEY", name == "HF_TOKEN":
			return "", fmt.Errorf("engine_args.%s is set from the rest of the unit", k)
		}
		if on, ok := u.EngineArgs[k].(bool); ok {
			settings[name] = map[bool]string{true: "on", false: "off"}[on]
			continue
		}
		v, err := scalar(u.EngineArgs[k])
		if err != nil {
			return "", fmt.Errorf("engine_args.%s: %w", k, err)
		}
		settings[name] = v
	}
	env["FAMILY"], env["MODEL"] = m.Family, m.Size
	for k, v := range settings {
		env[k] = v
	}
	return m.Repo, nil
}

func scalar(v any) (string, error) {
	switch v := v.(type) {
	case string:
		return v, nil
	case int, int64, uint64:
		return fmt.Sprint(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	}
	return "", errors.New("want a single value")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// hashOf fingerprints a value, so that a later run can tell whether it changed.
func hashOf(v any) string {
	raw, _ := json.Marshal(v) // map keys are sorted
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
