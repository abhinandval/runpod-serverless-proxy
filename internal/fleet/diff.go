package fleet

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

// Change is one setting that differs. Old is empty when it was not set.
type Change struct{ Field, Old, New string }

// RunPod reports this floor for an endpoint created without one.
const defaultMinCuda = "12.0"

// diff lists what must change on live to match want, and the patch doing it.
// Settings the configuration does not cover (data centers, volumes, a start
// command) are left alone.
func diff(live manage.Endpoint, want manage.CreateEndpointRequest) ([]Change, manage.UpdateEndpointRequest) {
	var changes []Change
	var patch manage.UpdateEndpointRequest
	differs := func(field, old, new string) bool {
		if old == new {
			return false
		}
		changes = append(changes, Change{field, old, new})
		return true
	}

	if differs("name", live.Name, want.Name) {
		patch.Name = want.Name
	}
	if differs("image", live.Image, want.Image) {
		patch.Image = want.Image
	}
	if differs("disk", gb(live.Disk), gb(want.Disk)) {
		patch.Disk = want.Disk
	}
	if differs("ports", list(live.Ports), list(want.Ports)) {
		patch.Ports = want.Ports
	}
	if env := diffEnv(live.Env, want.Env); len(env) > 0 {
		changes = append(changes, env...)
		patch.Env = want.Env // a PATCH replaces the whole map
	}

	var g manage.GPUConfig
	if live.GPU != nil {
		g = *live.GPU
	}
	cuda := g.MinCudaVersion
	if want.GPU.MinCudaVersion == "" && cuda == defaultMinCuda {
		cuda = ""
	}
	gpu := differs("gpu.pools", list(g.Pools), list(want.GPU.Pools))
	gpu = differs("gpu.exclude_types", list(g.ExcludedTypes), list(want.GPU.ExcludedTypes)) || gpu
	gpu = differs("gpu.count", number(g.Count), number(want.GPU.Count)) || gpu
	gpu = differs("gpu.min_cuda", cuda, want.GPU.MinCudaVersion) || gpu
	gpu = differs("gpu.allowed_cuda", list(g.AllowedCudaVersions), "") || gpu
	if gpu {
		patch.GPU = &manage.UpdateGPUConfig{Pools: want.GPU.Pools, ExcludedTypes: append([]string{}, want.GPU.ExcludedTypes...),
			Count: want.GPU.Count, AllowedCudaVersions: []string{}, MinCudaVersion: want.GPU.MinCudaVersion}
	}

	lw, ww := live.Workers, want.Workers
	w := differs("workers.min", optional(lw.Min), optional(ww.Min))
	w = differs("workers.max", optional(lw.Max), optional(ww.Max)) || w
	w = differs("workers.idle_timeout", secs(lw.IdleTimeout), secs(ww.IdleTimeout)) || w
	w = differs("workers.init_timeout", secs(lw.InitTimeout), secs(ww.InitTimeout)) || w
	if w {
		patch.Workers = ww
	}
	if differs("concurrency_per_worker", scaler(live.Scaling), scaler(want.Scaling)) {
		patch.Scaling = &want.Scaling
	}
	if differs("request_timeout", millis(live.Timeout), millis(want.Timeout)) {
		patch.Timeout = want.Timeout
	}
	if differs("flashboot", strings.ToLower(live.Flashboot), strings.ToLower(want.Flashboot)) {
		patch.Flashboot = want.Flashboot
	}
	return changes, patch
}

func diffEnv(live, want map[string]string) []Change {
	all := map[string]bool{}
	for k := range live {
		all[k] = true
	}
	for k := range want {
		all[k] = true
	}
	var out []Change
	for _, k := range sortedKeys(all) {
		old, had := live[k]
		new, has := want[k]
		if had == has && old == new {
			continue
		}
		c := Change{Field: "env." + k}
		if had {
			c.Old = shown(k, old, has)
		}
		if has {
			c.New = shown(k, new, true)
		}
		out = append(out, c)
	}
	return out
}

var (
	secretName = regexp.MustCompile(`(?i)token|key|secret|password|credential`)
	secretRef  = regexp.MustCompile(`^\{\{ *RUNPOD_SECRET_[^}]*\}\}$`)
)

// shown is an environment value fit for printing. Values that may be secrets,
// including any we did not set ourselves, are not shown.
func shown(name, value string, ours bool) string {
	switch {
	case secretRef.MatchString(value):
		return value
	case !ours, secretName.MatchString(name):
		return "(hidden value)"
	case value == "":
		return `""`
	}
	return value
}

func list(v []string) string {
	s := slices.Clone(v)
	slices.Sort(s) // RunPod gives these no order
	return strings.Join(s, ", ")
}

func number(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprint(n)
}

func unitOf(n int, unit string) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d %s", n, unit)
}

func gb(n int) string { return unitOf(n, "GB") }

func millis(n int) string {
	if n%1000 != 0 {
		return unitOf(n, "ms")
	}
	return unitOf(n/1000, "s")
}

func optional(p *int) string {
	if p == nil {
		return ""
	}
	return fmt.Sprint(*p)
}

func secs(p *int) string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("%d s", *p)
}

func scaler(s manage.Scaling) string {
	if s.Type == "" || s.Type == manage.ScalingRequestCount {
		return number(s.RequestCount)
	}
	return s.Type
}
