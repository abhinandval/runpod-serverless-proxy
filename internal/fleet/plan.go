package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

// Action is what has to happen to one unit's endpoint.
type Action string

const (
	Create  Action = "create"
	Update  Action = "update"
	Keep    Action = "keep"    // matches already
	Delete  Action = "delete"  // its unit left the configuration
	Forget  Action = "forget"  // like Delete, but the endpoint is gone already
	Blocked Action = "blocked" // see Step.Problem
	Skip    Action = "skip"    // the unit is not deployed by us
)

// Step is the plan for one unit.
type Step struct {
	Unit       string
	Name       string // the endpoint's name
	EndpointID string
	Action     Action
	Changes    []Change
	Notes      []string
	Problem    string // why the step is blocked

	want    target
	patch   manage.UpdateEndpointRequest
	recache bool // the cached model has to change, which patch cannot do
	version int  // RunPod's configuration version before the change
	record  bool // our database does not describe the endpoint yet
}

// SecretStep is the plan for the account secret holding the Hugging Face token.
type SecretStep struct {
	Name   string
	ID     string
	Action Action // Create, Update or Keep
	Note   string
}

// Plan is how the RunPod account differs from the configuration.
type Plan struct {
	Prefix string
	Secret *SecretStep // nil without a Hugging Face token
	Steps  []Step      // units in the configuration first, then leftovers
	// Strangers have our name prefix but are not in our database.
	Strangers []manage.Endpoint
}

// Count returns how many steps have the action.
func (p *Plan) Count(a Action) int {
	n := 0
	for _, s := range p.Steps {
		if s.Action == a {
			n++
		}
	}
	return n
}

// Build works out the plan. It only reads from RunPod.
func Build(ctx context.Context, cfg *config.Config, state record.FleetState, mc *manage.Client) (*Plan, error) {
	prefix := cfg.Fleet.NamePrefix
	if prefix == "" {
		prefix = defaultPrefix
	}
	if !prefixForm.MatchString(prefix) {
		return nil, fmt.Errorf("fleet.name_prefix %q: use letters, digits and dashes, starting with a letter", prefix)
	}
	if p := cfg.Fleet.Provider; p != "" && p != "runpod" {
		return nil, fmt.Errorf("fleet.provider %q is not supported, only runpod", p)
	}
	endpoints, err := mc.ListEndpoints(ctx, "", "")
	if err != nil {
		return nil, fmt.Errorf("list endpoints: %w", err)
	}
	gpus, err := mc.ListServerlessGPUs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list gpu types: %w", err)
	}
	b := &builder{prefix: prefix, state: state, gpus: gpus, byID: map[string]manage.Endpoint{}, byName: map[string]manage.Endpoint{}}
	for _, e := range endpoints {
		b.byID[e.ID], b.byName[e.Name] = e, e
	}
	if len(endpoints) > 0 {
		if b.cached, err = mc.CachedModels(ctx); err != nil {
			return nil, fmt.Errorf("list cached models: %w", err)
		}
	}
	p := &Plan{Prefix: prefix}

	deployed := false
	for _, u := range cfg.Units {
		deployed = deployed || skipReason(u) == ""
	}
	if token := cfg.Fleet.HFToken; token != "" && deployed {
		if p.Secret, err = planSecret(ctx, mc, prefix+"hf-token", token, state); err != nil {
			return nil, err
		}
		b.hfSecret = p.Secret.Name
	}

	known := map[string]bool{}
	for _, name := range sortedKeys(cfg.Units) {
		s := b.unit(name, cfg.Units[name])
		known[s.EndpointID] = true
		p.Steps = append(p.Steps, s)
	}
	for _, name := range sortedKeys(state.Deployments) {
		d := state.Deployments[name]
		known[d.EndpointID] = true
		if _, still := cfg.Units[name]; !still {
			s := b.leftover(d)
			known[s.EndpointID] = true
			p.Steps = append(p.Steps, s)
		}
	}
	for _, e := range endpoints {
		if strings.HasPrefix(e.Name, prefix) && !known[e.ID] {
			p.Strangers = append(p.Strangers, e)
		}
	}
	return p, nil
}

type builder struct {
	prefix, hfSecret string
	state            record.FleetState
	gpus             []manage.GPUType
	byID, byName     map[string]manage.Endpoint
	cached           map[string][]string // cached repositories by endpoint id
}

const cachedNote = "RunPod caches everything in that repository, not only the files used, at its current revision"

// cachesOnly reports whether repo is the one cached repository. An empty repo
// asks for none.
func cachesOnly(cached []string, repo string) bool {
	if repo == "" {
		return len(cached) == 0
	}
	return len(cached) == 1 && strings.EqualFold(cached[0], repo)
}

// skipReason says why a unit is not ours to deploy, or "" if it is.
func skipReason(u config.Unit) string {
	switch {
	case u.URL != "":
		return "has a fixed url"
	case u.Spec == nil && u.EndpointID != "":
		return "has an endpoint_id and no spec: deployed by hand"
	}
	return ""
}

func (b *builder) unit(name string, u config.Unit) Step {
	s := Step{Unit: name, Name: b.prefix + name, EndpointID: u.EndpointID}
	block := func(format string, args ...any) Step {
		s.Action, s.Problem = Blocked, fmt.Sprintf(format, args...)
		return s
	}
	if why := skipReason(u); why != "" {
		s.Action, s.Notes = Skip, []string{why}
		return s
	}
	if u.Spec == nil {
		return block("the unit has no spec, so there is nothing to deploy it on")
	}
	var err error
	if s.want, err = desired(name, u, b.prefix, b.hfSecret); err != nil {
		return block("%v", err)
	}
	notes, err := b.checkGPU(s.want.CreateEndpointRequest)
	if err != nil {
		return block("%v", err)
	}

	live, found, note, err := b.find(s.Name, u.EndpointID, b.state.Deployments[name])
	if err != nil {
		return block("%v", err)
	}
	if note != "" {
		s.Notes = append(s.Notes, note)
	}
	if !found {
		s.Action, s.EndpointID = Create, ""
		s.Changes, _ = diff(manage.Endpoint{}, s.want.CreateEndpointRequest)
		if s.want.Cached != "" {
			s.Changes = append(s.Changes, Change{Field: "model.cached", New: s.want.Cached})
			notes = append(notes, cachedNote)
		}
		s.Notes = append(s.Notes, notes...)
		return s
	}
	s.EndpointID = live.ID
	switch {
	case live.Type != s.want.Type:
		return block("endpoint %s is of type %s and RunPod cannot change that to %s: remove the unit, apply with --prune, then add it back", live.ID, live.Type, s.want.Type)
	case live.GPU == nil:
		return block("endpoint %s runs on CPU and RunPod cannot change that to GPU: remove the unit, apply with --prune, then add it back", live.ID)
	}
	if live.Version != nil {
		s.version = *live.Version
	}
	rec := b.state.Deployments[name]
	s.Changes, s.patch = diff(live, s.want.CreateEndpointRequest)
	if cached := b.cached[live.ID]; !cachesOnly(cached, s.want.Cached) {
		s.recache = true
		s.Changes = append(s.Changes, Change{"model.cached", list(cached), s.want.Cached})
		if s.want.Cached != "" {
			notes = append(notes, cachedNote)
		}
	}
	s.Action = Keep
	s.record = rec.EndpointID != live.ID || rec.SpecHash != hashOf(s.want)
	if len(s.Changes) > 0 {
		s.Action = Update
		s.Notes = append(s.Notes, notes...)
		if !s.record {
			s.Notes = append(s.Notes, "the configuration has not changed since the last apply; the endpoint has")
		}
	}
	return s
}

// find locates the unit's endpoint and makes sure it is ours to change.
func (b *builder) find(name, configured string, rec record.Deployment) (ep manage.Endpoint, found bool, note string, err error) {
	switch {
	case configured != "":
		// Naming the id in the configuration hands an endpoint over to us.
		if _, alive := b.byID[rec.EndpointID]; alive && rec.EndpointID != configured {
			return ep, false, "", fmt.Errorf("endpoint_id is %s, but the database says this unit runs on %s: remove endpoint_id to keep using that one", configured, rec.EndpointID)
		}
		if ep, found = b.byID[configured]; !found {
			return ep, false, "", fmt.Errorf("endpoint_id %s is not on this account: remove it to create a new endpoint", configured)
		}
		if rec.EndpointID != configured {
			note = "taken over because endpoint_id names it"
		}
	case rec.EndpointID != "":
		if ep, found = b.byID[rec.EndpointID]; !found {
			note = "endpoint " + rec.EndpointID + " from the last apply is gone"
			if other, taken := b.byName[name]; taken {
				return ep, false, "", takenError(name, other)
			}
			return ep, false, note, nil
		}
	case rec.EndpointName != "":
		// An apply was cut off while creating it.
		if ep, found = b.byName[rec.EndpointName]; found {
			note = "created by an apply that did not finish"
		}
	default:
		if other, taken := b.byName[name]; taken {
			return ep, false, "", takenError(name, other)
		}
	}
	if found && !strings.HasPrefix(ep.Name, b.prefix) {
		return ep, false, "", fmt.Errorf("endpoint %s is named %q, without our prefix %q, so it is left alone", ep.ID, ep.Name, b.prefix)
	}
	return ep, found, note, nil
}

func takenError(name string, ep manage.Endpoint) error {
	return fmt.Errorf("an endpoint named %s (%s) exists but is not in the database: set endpoint_id: %s on the unit to take it over, or delete it", name, ep.ID, ep.ID)
}

// leftover plans for a recorded endpoint whose unit is no longer configured.
func (b *builder) leftover(d record.Deployment) Step {
	s := Step{Unit: d.Unit, Name: d.EndpointName, EndpointID: d.EndpointID, Action: Delete}
	ep, found := b.byID[d.EndpointID]
	if d.EndpointID == "" {
		ep, found = b.byName[d.EndpointName]
	}
	if !found {
		s.Action = Forget
		return s
	}
	s.EndpointID, s.Name = ep.ID, ep.Name
	if !strings.HasPrefix(ep.Name, b.prefix) {
		s.Action = Blocked
		s.Problem = fmt.Sprintf("endpoint %s is named %q, without our prefix %q, so it is not deleted", ep.ID, ep.Name, b.prefix)
	}
	return s
}

// checkGPU compares the GPU selection with RunPod's catalog and says what it
// may cost.
func (b *builder) checkGPU(want manage.CreateEndpointRequest) (notes []string, err error) {
	var pools, inPools, eligible []string
	price, stock := 0.0, false
	for _, g := range b.gpus {
		if g.Pool == nil {
			continue
		}
		if !slices.Contains(pools, *g.Pool) {
			pools = append(pools, *g.Pool)
		}
		if !slices.Contains(want.GPU.Pools, *g.Pool) {
			continue
		}
		inPools = append(inPools, g.ID)
		if slices.Contains(want.GPU.ExcludedTypes, g.ID) {
			continue
		}
		eligible = append(eligible, g.ID)
		price = max(price, g.Price.Serverless)
		stock = stock || g.Availability != "NONE"
	}
	for _, p := range want.GPU.Pools {
		if !slices.Contains(pools, p) {
			return nil, fmt.Errorf("spec.gpu.pools: RunPod has no pool %q, only %s", p, list(pools))
		}
	}
	for _, t := range want.GPU.ExcludedTypes {
		if !slices.Contains(inPools, t) {
			return nil, fmt.Errorf("spec.gpu.exclude_types: %q is not in the chosen pools, which have %s", t, list(inPools))
		}
	}
	if len(eligible) == 0 {
		return nil, errors.New("spec.gpu.exclude_types leaves no GPU type to run on")
	}
	hourly := price * float64(want.GPU.Count)
	notes = append(notes, fmt.Sprintf("runs on %s; at most $%.2f an hour for each running worker", list(eligible), hourly))
	if n := *want.Workers.Min; n > 0 {
		notes = append(notes, fmt.Sprintf("min_workers %d is billed all the time: about $%.2f a day", n, hourly*24*float64(n)))
	}
	if !stock {
		notes = append(notes, "none of these GPU types is available right now")
	}
	return notes, nil
}

func planSecret(ctx context.Context, mc *manage.Client, name, token string, state record.FleetState) (*SecretStep, error) {
	secrets, err := mc.ListSecrets(ctx)
	if err != nil {
		return nil, fmt.Errorf("list account secrets (needed because fleet.hf_token is set): %w", err)
	}
	s := &SecretStep{Name: name, Action: Create}
	for _, have := range secrets {
		if have.Name != name {
			continue
		}
		s.ID, s.Action = have.ID, Keep
		switch rec := state.Secrets[name]; {
		case rec.ID != have.ID:
			s.Note = "not created by this database, so its value is used unchecked; delete it on RunPod to have it created again"
		case rec.Fingerprint != hashOf(token):
			s.Action = Update
		}
	}
	return s, nil
}
