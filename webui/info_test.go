package webui

import (
	"net/http"
	"slices"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// The pages offer a compute resource's queues and browse a filesystem
// from its root: resourcesOf takes them from the configuration.
func TestResourcesOfQueuesAndRoots(t *testing.T) {
	cases := []struct {
		name       string
		params     mapParams
		queues     []string
		anyQueue   bool
		batchQueue string
	}{
		{"AP default", mapParams{"IRI_COMPUTE_RESOURCES": "pool"}, []string{"default"}, false, ""},
		{"AP list", mapParams{"IRI_COMPUTE_RESOURCES": "pool", "IRI_COMPUTE_pool_QUEUE": "short, long"}, []string{"short", "long"}, false, ""},
		{"AP any", mapParams{"IRI_COMPUTE_RESOURCES": "pool", "IRI_COMPUTE_pool_QUEUE": "short *"}, []string{"short"}, true, ""},
		{"CE", mapParams{
			"IRI_BACKEND":           "ce",
			"IRI_COMPUTE_RESOURCES": "pool", "IRI_COMPUTE_pool_QUEUE": "debug",
		}, nil, false, "debug"},
	}
	checks := 0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := mapParams{
				"IRI_FACILITY_NAME": "Test Facility", "IRI_FACILITY_SHORT_NAME": "test",
				"IRI_FILESYSTEMS": "home", "IRI_FILESYSTEM_home_ROOT": "/home/",
			}
			for k, v := range c.params {
				p[k] = v
			}
			cfg, err := config.FromParams(p)
			if err != nil {
				t.Fatalf("configuration: %v", err)
			}
			res := resourcesOf(cfg)
			var compute, home *Resource
			for i := range res {
				switch res[i].Kind {
				case config.KindCompute:
					compute = &res[i]
				case config.KindFilesystem:
					home = &res[i]
				}
			}
			if compute == nil || home == nil {
				t.Fatalf("resources: %+v", res)
			}
			if !slices.Equal(compute.Queues, c.queues) || compute.AnyQueue != c.anyQueue || compute.BatchQueue != c.batchQueue {
				t.Errorf("compute: queues %q any %v batch %q; want %q %v %q", compute.Queues, compute.AnyQueue, compute.BatchQueue, c.queues, c.anyQueue, c.batchQueue)
			}
			if home.Root != "/home" {
				t.Errorf("filesystem root %q, want /home", home.Root)
			}
			checks++
		})
	}
	if checks != len(cases) {
		t.Fatalf("%d of %d cases checked", checks, len(cases))
	}
}

// /web/api/info gives each compute resource's queues and each
// filesystem's root, and nothing of either to the other kind.
func TestInfoQueuesAndRoots(t *testing.T) {
	e := newEnv(t, func(o *Options) {
		o.Resources = []Resource{
			{ID: "c1", Name: "pool", Kind: "compute", Queues: []string{"short", "long"}},
			{ID: "c2", Name: "ce", Kind: "compute", BatchQueue: "debug"},
			{ID: "f1", Name: "home", Kind: "filesystem", Root: "/home"},
		}
	})
	var info struct {
		Resources []map[string]any `json:"resources"`
	}
	if code := e.browser().getJSON("/web/api/info", &info); code != http.StatusOK {
		t.Fatalf("info: %d", code)
	}
	if len(info.Resources) != 3 {
		t.Fatalf("resources: %v", info.Resources)
	}
	want := []map[string]any{
		{"id": "c1", "queues": []any{"short", "long"}, "any_queue": false},
		{"id": "c2", "queues": []any{}, "any_queue": false, "batch_queue": "debug"},
		{"id": "f1", "root": "/home"},
	}
	for i, w := range want {
		got := info.Resources[i]
		for k, v := range w {
			if !equalJSON(got[k], v) {
				t.Errorf("resource %d: %s = %v, want %v", i, k, got[k], v)
			}
		}
	}
	if _, ok := info.Resources[2]["queues"]; ok {
		t.Error("a filesystem has queues")
	}
	if _, ok := info.Resources[0]["root"]; ok {
		t.Error("a compute resource has a root")
	}
}

func equalJSON(a, b any) bool {
	as, aok := a.([]any)
	bs, bok := b.([]any)
	if aok && bok {
		return slices.Equal(as, bs)
	}
	return a == b
}
