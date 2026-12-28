package install

import (
	"context"
	"fmt"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
)

// The gate is a command of the server image: it is left out when nobody
// knows that the image has it.
func TestTheGateNeedsAServerImageThatHasIt(t *testing.T) {
	for what, tc := range map[string]struct {
		vars map[string]string
		want string
	}{
		"a release":                    {map[string]string{VarVersion: "v1.9.0"}, "true"},
		"a development build":          {map[string]string{VarVersion: "v1.9.0-4-gabcdef"}, "false"},
		"a development build's server": {map[string]string{VarVersion: "dev", VarServerImage: "server:dev"}, "true"},
		"turned off":                   {map[string]string{VarVersion: "v1.9.0", VarRegistryGate: "false"}, "false"},
		"another registry":             {map[string]string{VarVersion: "v1.9.0", VarRegistryIP: ""}, "false"},
	} {
		vars := map[string]string{VarDomain: "example.test", VarRegistryIP: "10.96.0.50"}
		for k, v := range tc.vars {
			vars[k] = v
		}
		got := derivedVars(vars, nil)[VarRegistryGate]
		if v := vars[VarRegistryGate]; v != "" {
			got = v
		}
		if got != tc.want {
			t.Errorf("%s: %s = %q, want %q", what, VarRegistryGate, got, tc.want)
		}
	}
}

// With the gate, it alone answers on the registry's port, and the registry
// on an address of its pod; without it the pod is as it was. Both keep the
// storage's settings.
func TestTheGateStandsBeforeTheRegistry(t *testing.T) {
	for _, bucket := range []string{"", "images"} {
		for _, gated := range []bool{true, false} {
			name := fmt.Sprintf("bucket %q, gate %v", bucket, gated)
			vars := map[string]string{VarDomain: "example.test", VarServerImage: "server:dev", VarRegistryGate: fmt.Sprint(gated)}
			if bucket != "" {
				vars[VarRegistryBucket], vars[VarRegistryRegion], vars[VarRegistryEndpoint] = bucket, "region-1", "https://objects.example.com"
			}
			eng, err := New(nil, Options{Profile: "local", Vars: vars, Reporter: &quiet{}})
			if err != nil {
				t.Fatal(err)
			}
			c := eng.components["registry"]
			if !slices.Contains(c.Hooks, "registry-project-key") {
				t.Errorf("registry hooks %v do not make the key", c.Hooks)
			}
			objs, err := eng.renderComponent(c)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(objs, func(o *unstructured.Unstructured) bool { return o.GetKind() == "Deployment" })
			spec, _, _ := unstructured.NestedMap(objs[i].Object, "spec", "template", "spec")
			answers, addr, images, s3 := map[string]string{}, "", map[string]string{}, false
			for _, raw := range spec["containers"].([]interface{}) {
				ct := raw.(map[string]interface{})
				images[ct["name"].(string)] = ct["image"].(string)
				ports, _, _ := unstructured.NestedSlice(ct, "ports")
				for _, p := range ports {
					p := p.(map[string]interface{})
					answers[p["name"].(string)] += ct["name"].(string)
				}
				env, _, _ := unstructured.NestedSlice(ct, "env")
				for _, e := range env {
					e := e.(map[string]interface{})
					if ct["name"] == "registry" && e["name"] == "REGISTRY_HTTP_ADDR" {
						addr = e["value"].(string)
					}
					s3 = s3 || e["name"] == "AWS_ACCESS_KEY_ID"
				}
			}
			volumes := map[string]bool{}
			for _, v := range spec["volumes"].([]interface{}) {
				volumes[v.(map[string]interface{})["name"].(string)] = true
			}
			if !s3 || !volumes["config"] || !volumes["tls"] || !volumes["auth"] || volumes["data"] == (bucket != "") {
				t.Errorf("%s: volumes %v, storage credentials %v", name, volumes, s3)
			}
			if answers["debug"] != "registry" {
				t.Errorf("%s: ports %v", name, answers)
			}
			if gated && (answers["https"] != "gate" || addr != "127.0.0.1:5002" || images["gate"] != "server:dev" || !volumes["gate-keys"] || !volumes["gate-credential"]) {
				t.Errorf("%s: ports %v, the registry at %q, images %v, volumes %v", name, answers, addr, images, volumes)
			}
			if !gated && (answers["https"] != "registry" || addr != "" || len(images) != 1 || volumes["gate-keys"]) {
				t.Errorf("%s: ports %v, the registry at %q, images %v, volumes %v", name, answers, addr, images, volumes)
			}
		}
	}
}

// Where the server image may be in a private registry, the registry's pod
// has the server's pull secret; and only the port the gate answers on is
// open to projects.
func TestTheGatesImageAndPorts(t *testing.T) {
	for profile, want := range map[string]string{"oci": ImagePullSecretName, "aws": "", "local": ""} {
		for _, bucket := range []string{"", "images"} {
			vars := map[string]string{VarDomain: "example.test", VarServerImage: "registry.example/server:v1", VarRegistryGate: "true"}
			if bucket != "" {
				vars[VarRegistryBucket], vars[VarRegistryRegion], vars[VarRegistryEndpoint] = bucket, "region-1", "https://objects.example.com"
			}
			eng, err := New(nil, Options{Profile: profile, Vars: vars, Reporter: &quiet{}})
			if err != nil {
				t.Fatal(err)
			}
			objs, err := eng.renderComponent(eng.components["registry"])
			if err != nil {
				t.Fatal(err)
			}
			got, open := "", map[string]int{}
			for _, o := range objs {
				switch o.GetKind() {
				case "Deployment":
					refs, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "imagePullSecrets")
					for _, r := range refs {
						got += r.(map[string]interface{})["name"].(string)
					}
				case "NetworkPolicy":
					rules, _, _ := unstructured.NestedSlice(o.Object, "spec", "ingress")
					for _, r := range rules {
						r := r.(map[string]interface{})
						from, _ := r["from"].([]interface{})
						for _, p := range r["ports"].([]interface{}) {
							open[fmt.Sprint(p.(map[string]interface{})["port"])] = len(from)
						}
					}
				}
			}
			if got != want {
				t.Errorf("%s, bucket %q: pull secrets %q, want %q", profile, bucket, got, want)
			}
			if from, ok := open["5000"]; !ok || from != 0 || open["5001"] != 2 || len(open) != 2 {
				t.Errorf("%s, bucket %q: ports and how many may reach each: %v", profile, bucket, open)
			}
		}
	}
}

func TestTheProjectsKeyIsGeneratedOnceAndKept(t *testing.T) {
	ctx := context.Background()
	cs := fake.NewClientset()
	e := fakeEngine(ctx, cs, map[string]string{})
	c := &Component{Name: "registry", Namespace: "shpyrd-system"}
	var first string
	for range 2 {
		if err := registryProjectKeyHook(ctx, e, c); err != nil {
			t.Fatal(err)
		}
		sec, err := cs.CoreV1().Secrets(c.Namespace).Get(ctx, RegistryProjectKeyName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got := string(sec.Data[RegistryProjectKey])
		if len(got) != 64 || (first != "" && got != first) {
			t.Errorf("key = %q, was %q", got, first)
		}
		first = got
	}
}
