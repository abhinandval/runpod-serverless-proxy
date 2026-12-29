package manage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Cached models are only in RunPod's GraphQL API: REST v2 neither shows them
// nor touches them.

// graphql runs one GraphQL operation and decodes its data into out.
func (c *Client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	resp := struct {
		Data   any `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}{Data: out}
	body := map[string]any{"query": query}
	if vars != nil {
		body["variables"] = vars
	}
	if err := c.do(ctx, http.MethodPost, "/graphql", nil, body, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, len(resp.Errors))
		for i, e := range resp.Errors {
			msgs[i] = e.Message
		}
		return errors.New("runpod graphql: " + strings.Join(msgs, "; "))
	}
	return nil
}

// CachedModels returns the Hugging Face repositories cached for each endpoint,
// by endpoint id. Endpoints without any are left out.
func (c *Client) CachedModels(ctx context.Context) (map[string][]string, error) {
	var data struct {
		Myself struct {
			Endpoints []struct {
				ID              string   `json:"id"`
				ModelReferences []string `json:"modelReferences"`
			} `json:"endpoints"`
		} `json:"myself"`
	}
	if err := c.graphql(ctx, `{myself{endpoints{id modelReferences}}}`, nil, &data); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, e := range data.Myself.Endpoints {
		if len(e.ModelReferences) > 0 {
			out[e.ID] = repos(e.ModelReferences)
		}
	}
	return out, nil
}

// What saveEndpoint has to be sent back so that it changes nothing else.
const endpointFields = `id name type gpuIds idleTimeout locations flashBootType scalerType scalerValue templateId workersMax workersMin`

// SetCachedModel makes RunPod keep the repository, at its current revision, on
// the hosts that run the endpoint. An empty repo removes the cached model. It
// returns the repositories RunPod reports afterwards.
//
// saveEndpoint rewrites the endpoint from the fields it is sent, and it does
// not cover everything REST v2 does: check the endpoint afterwards.
func (c *Client) SetCachedModel(ctx context.Context, id, repo string) ([]string, error) {
	var data struct {
		Myself struct {
			Endpoints []map[string]any `json:"endpoints"`
		} `json:"myself"`
	}
	if err := c.graphql(ctx, `{myself{endpoints{`+endpointFields+`}}}`, nil, &data); err != nil {
		return nil, err
	}
	var input map[string]any
	for _, e := range data.Myself.Endpoints {
		if e["id"] == id {
			input = e
		}
	}
	if input == nil {
		return nil, fmt.Errorf("runpod graphql: no endpoint %s", id)
	}
	for k, v := range input {
		if v == nil {
			delete(input, k)
		}
	}
	refs := []string{}
	if repo != "" {
		refs = append(refs, repo)
	}
	input["modelReferences"] = refs
	var saved struct {
		SaveEndpoint struct {
			ModelReferences []string `json:"modelReferences"`
		} `json:"saveEndpoint"`
	}
	err := c.graphql(ctx, `mutation($input:EndpointInput!){saveEndpoint(input:$input){id modelReferences}}`, map[string]any{"input": input}, &saved)
	if err != nil {
		return nil, err
	}
	return repos(saved.SaveEndpoint.ModelReferences), nil
}

// repos turns model references into "owner/name". RunPod answers with a URL
// that also has the pinned revision, whatever form it was given.
func repos(refs []string) []string {
	out := make([]string, len(refs))
	for i, ref := range refs {
		_, path, isURL := strings.Cut(ref, "://")
		if isURL {
			_, path, _ = strings.Cut(path, "/") // drop the host
		} else {
			path = ref
		}
		parts := strings.SplitN(path, "/", 3)
		if len(parts) > 1 {
			name := parts[1]
			if i := strings.IndexAny(name, ":@?#"); i >= 0 {
				name = name[:i]
			}
			path = parts[0] + "/" + name
		}
		out[i] = path
	}
	return out
}
