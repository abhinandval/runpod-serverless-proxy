package manage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestReposDropsHostAndRevision(t *testing.T) {
	got := repos([]string{"org/m", "https://huggingface.co/org/m", "https://huggingface.co/org/m:abc123", "https://huggingface.co/org/m/tree/abc123", "org/m@abc"})
	for i, r := range got {
		if r != "org/m" {
			t.Errorf("%d: %q", i, r)
		}
	}
}

func TestSetCachedModelSendsTheEndpointBack(t *testing.T) {
	var input map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string                    `json:"query"`
			Variables map[string]map[string]any `json:"variables"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/graphql" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if strings.HasPrefix(body.Query, "mutation") {
			input = body.Variables["input"]
			io.WriteString(w, `{"data":{"saveEndpoint":{"id":"ep1","modelReferences":["https://huggingface.co/org/m:abc"]}}}`)
			return
		}
		io.WriteString(w, `{"data":{"myself":{"endpoints":[{"id":"ep0","workersMax":9},{"id":"ep1","name":"n","type":"LB","workersMax":3,"locations":null}]}}}`)
	})
	got, err := c.SetCachedModel(context.Background(), "ep1", "org/m")
	if err != nil || !reflect.DeepEqual(got, []string{"org/m"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	want := map[string]any{"id": "ep1", "name": "n", "type": "LB", "workersMax": 3.0, "modelReferences": []any{"org/m"}}
	if !reflect.DeepEqual(input, want) {
		t.Errorf("input = %v, want %v", input, want)
	}
	if _, err := c.SetCachedModel(context.Background(), "gone", "org/m"); err == nil {
		t.Error("want an error for an unknown endpoint")
	}
}

func TestGraphQLErrorsAreErrors(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":null,"errors":[{"message":"not allowed"}]}`)
	})
	if _, err := c.CachedModels(context.Background()); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("err = %v", err)
	}
}
