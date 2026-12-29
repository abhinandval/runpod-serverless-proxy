package fleet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

// Applier carries out a plan.
type Applier struct {
	Client *manage.Client
	Store  *record.Fleet
	Prune  bool // also delete endpoints whose unit left the configuration
	Logf   func(format string, args ...any)
}

// Pending reports whether applying the plan would change anything on RunPod or
// forget an endpoint. Without that, Apply only brings our records up to date.
func (p *Plan) Pending(prune bool) bool {
	if p.Secret != nil && p.Secret.Action != Keep {
		return true
	}
	for _, s := range p.Steps {
		switch s.Action {
		case Create, Update:
			return true
		case Delete, Forget:
			if prune {
				return true
			}
		}
	}
	return false
}

// Apply makes the changes in the plan. One unit's failure does not stop the
// others. Deletions come last, so replacements exist before old units go.
func (a *Applier) Apply(ctx context.Context, p *Plan, hfToken string) error {
	if p.Secret != nil {
		if err := a.secret(ctx, p.Secret, hfToken); err != nil {
			return fmt.Errorf("secret %s: %w", p.Secret.Name, err) // every endpoint refers to it
		}
	}
	var errs []error
	for _, action := range []Action{Keep, Update, Create, Forget, Delete} {
		for _, s := range p.Steps {
			if s.Action != action {
				continue
			}
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			if err := a.step(ctx, p.Prefix, s); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.Unit, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (a *Applier) secret(ctx context.Context, s *SecretStep, token string) error {
	id := s.ID
	switch s.Action {
	case Create:
		made, err := a.Client.CreateSecret(ctx, s.Name, token)
		if err != nil {
			return err
		}
		id = made.ID
	case Update:
		if err := a.Client.UpdateSecret(ctx, id, token); err != nil {
			return err
		}
	default:
		return nil
	}
	a.Logf("secret %s: stored", s.Name)
	return a.Store.SaveSecret(record.FleetSecret{Name: s.Name, ID: id, Fingerprint: hashOf(token)})
}

func (a *Applier) step(ctx context.Context, prefix string, s Step) error {
	switch s.Action {
	case Keep:
		if !s.record {
			return nil
		}
		return a.Store.SaveDeployment(deployment(s, s.EndpointID, s.version))
	case Update:
		ep, err := a.update(ctx, s)
		if err != nil {
			return explain(err, s.Name)
		}
		if err := a.save(s, ep); err != nil {
			return err
		}
		a.Logf("%s: updated endpoint %s", s.Unit, s.EndpointID)
		if ep.Version != nil && *ep.Version != s.version {
			a.Logf("%s: standby workers may still start with the old settings and answer the first requests (apply -wait waits until they are gone)", s.Unit)
		}
		return settled(ep, s.want.CreateEndpointRequest)
	case Create:
		return a.create(ctx, s)
	case Forget:
		if !a.Prune {
			return nil
		}
		return a.Store.DeleteDeployment(s.Unit)
	case Delete:
		if !a.Prune {
			return nil
		}
		return a.delete(ctx, prefix, s)
	}
	return nil
}

func (a *Applier) create(ctx context.Context, s Step) error {
	// Leave a trace first: if we are cut off before the id is stored, the next
	// plan finds the endpoint by its name and knows it is ours.
	if err := a.Store.SaveDeployment(record.Deployment{Unit: s.Unit, EndpointName: s.Name}); err != nil {
		return err
	}
	ep, err := a.Client.CreateEndpoint(ctx, s.want.CreateEndpointRequest)
	if err != nil {
		var refused *manage.APIError
		if errors.As(err, &refused) && refused.Status < 500 {
			// Nothing was created, so there is nothing to find later.
			return errors.Join(explain(err, s.Name), a.Store.DeleteDeployment(s.Unit))
		}
		return fmt.Errorf("%w (it is unclear whether the endpoint was created; run plan to see)", err)
	}
	a.Logf("%s: created endpoint %s (%s)", s.Unit, s.Name, ep.ID)
	if err := a.save(s, ep); err != nil {
		return err
	}
	if s.want.Cached != "" {
		if ep, err = a.cache(ctx, ep.ID, s.want); err != nil {
			return fmt.Errorf("the endpoint works but its model is not cached; apply again to retry: %w", err)
		}
		if err := a.save(s, ep); err != nil {
			return err
		}
	}
	return settled(ep, s.want.CreateEndpointRequest)
}

func (a *Applier) update(ctx context.Context, s Step) (ep *manage.Endpoint, err error) {
	if !s.recache || len(s.Changes) > 1 { // something other than the cached model changes
		if ep, err = a.Client.UpdateEndpoint(ctx, s.EndpointID, s.patch); err != nil {
			return nil, err
		}
	}
	if s.recache {
		return a.cache(ctx, s.EndpointID, s.want)
	}
	return ep, nil
}

// cache sets the cached model and returns the endpoint as it is afterwards.
// The API for it rewrites the whole endpoint without covering every setting,
// so anything it lost is put back.
func (a *Applier) cache(ctx context.Context, id string, want target) (*manage.Endpoint, error) {
	got, err := a.Client.SetCachedModel(ctx, id, want.Cached)
	if err != nil {
		return nil, fmt.Errorf("cached model: %w", err)
	}
	if !cachesOnly(got, want.Cached) {
		return nil, fmt.Errorf("cached model: asked RunPod for %q, it reports %q", want.Cached, list(got))
	}
	ep, err := a.Client.GetEndpoint(ctx, id)
	if err != nil {
		return nil, err
	}
	if lost, patch := diff(*ep, want.CreateEndpointRequest); len(lost) > 0 {
		return a.Client.UpdateEndpoint(ctx, id, patch)
	}
	return ep, nil
}

func (a *Applier) delete(ctx context.Context, prefix string, s Step) error {
	// The plan may have waited for a confirmation; look again before deleting.
	ep, err := a.Client.GetEndpoint(ctx, s.EndpointID)
	switch {
	case isStatus(err, http.StatusNotFound):
		return a.Store.DeleteDeployment(s.Unit)
	case err != nil:
		return err
	case !strings.HasPrefix(ep.Name, prefix):
		return fmt.Errorf("endpoint %s is now named %q, so it is not deleted", s.EndpointID, ep.Name)
	}
	if err := a.Client.DeleteEndpoint(ctx, s.EndpointID); err != nil && !isStatus(err, http.StatusNotFound) {
		return explain(err, s.Name)
	}
	a.Logf("%s: deleted endpoint %s (%s)", s.Unit, s.Name, s.EndpointID)
	return a.Store.DeleteDeployment(s.Unit)
}

func (a *Applier) save(s Step, ep *manage.Endpoint) error {
	version := 0
	if ep.Version != nil {
		version = *ep.Version
	}
	if err := a.Store.SaveDeployment(deployment(s, ep.ID, version)); err != nil {
		return fmt.Errorf("endpoint %s exists on RunPod but could not be recorded: %w", ep.ID, err)
	}
	return nil
}

func deployment(s Step, id string, version int) record.Deployment {
	return record.Deployment{Unit: s.Unit, EndpointName: s.Name, EndpointID: id, SpecHash: hashOf(s.want), Image: s.want.Image, Version: version}
}

// settled checks that RunPod reports back what it was asked for.
func settled(ep *manage.Endpoint, want manage.CreateEndpointRequest) error {
	left, _ := diff(*ep, want)
	if len(left) == 0 {
		return nil
	}
	fields := make([]string, len(left))
	for i, c := range left {
		fields[i] = c.Field
	}
	return fmt.Errorf("RunPod accepted the request but still reports other values for %s", strings.Join(fields, ", "))
}

func isStatus(err error, status int) bool {
	var e *manage.APIError
	return errors.As(err, &e) && e.Status == status
}

// explain adds what to do about the rejections we know.
func explain(err error, name string) error {
	var e *manage.APIError
	if !errors.As(err, &e) {
		return err
	}
	text := strings.ToLower(e.Error() + " " + e.Body)
	switch {
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden:
		return fmt.Errorf("the management key may not change serverless endpoints: %w", err)
	case e.Status < 500 && strings.Contains(text, "flashboot"):
		return fmt.Errorf("RunPod limits how many endpoints may use FlashBoot; set flashboot: off here or on another unit: %w", err)
	case e.Status < 500 && strings.Contains(text, "must be unique"):
		return fmt.Errorf("the name %s is taken; RunPod keeps a deleted endpoint's name for a while, so wait and apply again or rename the unit: %w", name, err)
	}
	return err
}

// Resolve fills in the endpoint of every unit that `apply` has deployed.
func Resolve(cfg *config.Config, state record.FleetState) {
	for name, u := range cfg.Units {
		if u.EndpointID == "" && u.URL == "" {
			u.EndpointID = state.Deployments[name].EndpointID
			cfg.Units[name] = u
		}
	}
}
