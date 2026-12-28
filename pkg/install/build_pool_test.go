package install

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A build pool that would not keep the builds apart, or has no node, is
// refused before anything changes (shpyrd-spec-013).
func TestInitChecksTheBuildPool(t *testing.T) {
	for what, tc := range map[string]struct {
		apps, build, data string
		only              []string
		says              string // "" = accepted
	}{
		"none":                      {apps: "apps"},
		"its own nodes":             {apps: "apps", build: "builds"},
		"without an apps pool":      {build: "builds", says: VarAppsPool},
		"the apps pool":             {apps: "apps", build: "apps", says: "Dockerfile builds alone"},
		"the platform pool":         {apps: "apps", build: "platform", says: "Dockerfile builds alone"},
		"the data pool":             {apps: "apps", build: "data", data: "data", says: "Dockerfile builds alone"},
		"no node":                   {apps: "apps", build: "elsewhere", says: "shpyrd.io/pool=elsewhere, where Dockerfile builds"},
		"no node, server untouched": {apps: "apps", build: "elsewhere", only: []string{"registry"}},
	} {
		vars := map[string]string{VarDomain: "example.com", VarAppsPool: tc.apps, VarBuildPool: tc.build, VarDataPool: tc.data}
		eng, _ := poolEngine(t, "oci", vars, node("a", "apps"), node("p", "platform"), node("d", "data"), node("b", "builds"))
		eng.opts.Only = tc.only
		err := eng.checkPools(context.Background())
		if (err == nil) != (tc.says == "") || (err != nil && !strings.Contains(err.Error(), tc.says)) {
			t.Errorf("%s: %v, want %q", what, err, tc.says)
		}
	}
}

// The autoscaler sizes the apps pool alone, or the build pool too.
func TestTheAutoscalerSizesTheBuildPool(t *testing.T) {
	for what, tc := range map[string]struct {
		set  map[string]string
		want string
		says string
	}{
		"no build pool":   {nil, "--nodes=2:4:apps-id", ""},
		"by default":      {map[string]string{VarBuildNodePoolID: "builds-id"}, "--nodes=2:4:apps-id --nodes=1:3:builds-id", ""},
		"as said":         {map[string]string{VarBuildNodePoolID: "builds-id", VarBuildNodeMinCount: "2", VarBuildNodeMaxCount: "6"}, "--nodes=2:4:apps-id --nodes=2:6:builds-id", ""},
		"empty at rest":   {map[string]string{VarBuildNodePoolID: "builds-id", VarBuildNodeMinCount: "0"}, "", "at least one node"},
		"the wrong way":   {map[string]string{VarBuildNodePoolID: "builds-id", VarBuildNodeMinCount: "5"}, "", "at most as many"},
		"not even number": {map[string]string{VarBuildNodePoolID: "builds-id", VarBuildNodeMaxCount: "many"}, "", VarBuildNodeMaxCount},
	} {
		vars := map[string]string{VarDomain: "example.com", VarNodePoolID: "apps-id", VarNodeMinCount: "2", VarNodeMaxCount: "4"}
		for k, v := range tc.set {
			vars[k] = v
		}
		eng, err := New(nil, Options{Profile: "oci", Vars: vars, Reporter: &quiet{}})
		if err != nil {
			t.Fatal(err)
		}
		objs, err := eng.renderComponent(eng.components[autoscalerComponent])
		if tc.says != "" {
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%s: %v, want %q", what, err, tc.says)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", what, err)
			continue
		}
		var nodes []string
		last := ""
		for _, o := range objs {
			if o.GetKind() != "Deployment" {
				continue
			}
			cs, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
			command, _, _ := unstructured.NestedStringSlice(cs[0].(map[string]interface{}), "command")
			for _, arg := range command {
				if strings.HasPrefix(arg, "--nodes=") {
					nodes = append(nodes, arg)
				}
				last = arg
			}
		}
		if got := strings.Join(nodes, " "); got != tc.want || last != "--v=2" {
			t.Errorf("%s: %s (last argument %s), want %s", what, got, last, tc.want)
		}
	}
}
