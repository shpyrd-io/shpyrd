package install

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/shpyrd-io/shpyrd/pkg/kube"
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
		"this release's image":         {map[string]string{VarVersion: "v1.9.0", VarServerImage: ServerImageRepo + ":v1.9.0"}, "true"},
		"a later release's":            {map[string]string{VarVersion: "v1.9.0", VarServerImage: ServerImageRepo + ":v1.10.0@sha256:0"}, "true"},
		"an earlier release's":         {map[string]string{VarVersion: "v1.10.0", VarServerImage: ServerImageRepo + ":v1.9.0"}, "false"},
		"a release's, by a dev build":  {map[string]string{VarVersion: "dev", VarServerImage: ServerImageRepo + ":v1.9.0"}, "false"},
		"a release's, by digest":       {map[string]string{VarVersion: "v1.9.0", VarServerImage: ServerImageRepo + "@sha256:0"}, "false"},
		"a tag that is no release's":   {map[string]string{VarVersion: "v1.9.0", VarServerImage: ServerImageRepo + ":1.9.0"}, "false"},
		"the latest release's":         {map[string]string{VarVersion: "v1.9.0", VarServerImage: ServerImageRepo + ":latest"}, "false"},
		"a neighbour's name":           {map[string]string{VarVersion: "v1.9.0", VarServerImage: ServerImageRepo + "-mine:v1.0.0"}, "true"},
		"an image for the gate":        {map[string]string{VarVersion: "dev", VarRegistryGateImage: "server:fixed"}, "true"},
		"the operator's own":           {map[string]string{VarVersion: "v1.9.0", VarServerImage: "registry.example/server:v1.0.0"}, "true"},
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

// A run that would leave the gate out for the lack of an image keeps the one
// the cluster has, with its image; one told to leave it out does.
func TestAGateIsNotTakenOutForTheLackOfAnImage(t *testing.T) {
	gated := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: DefaultSystemNamespace}}
	gated.Spec.Template.Spec.Containers = []corev1.Container{{Name: "registry", Image: "registry:3"}, {Name: "gate", Image: "server:live"}}
	bare := gated.DeepCopy()
	bare.Spec.Template.Spec.Containers = bare.Spec.Template.Spec.Containers[:1]
	for what, tc := range map[string]struct {
		vars  map[string]string
		live  *appsv1.Deployment
		image string // of the gate, "" = no gate
	}{
		"a gate":          {nil, gated, "server:live"},
		"no gate":         {nil, bare, ""},
		"no registry yet": {nil, nil, ""},
		"told to":         {map[string]string{VarRegistryGate: "false"}, gated, ""},
		"a gate's image":  {map[string]string{VarRegistryGateImage: "server:fixed"}, gated, "server:fixed"},
		"with an image":   {map[string]string{VarServerImage: "server:new"}, gated, "server:new"},
	} {
		vars := mergeVars(map[string]string{VarDomain: "example.test"}, tc.vars)
		eng, err := New(nil, Options{Profile: "local", Version: "v1.9.0-4-gabcdef", Vars: vars, Reporter: &quiet{}})
		if err != nil {
			t.Fatal(err)
		}
		cs := fake.NewClientset()
		if tc.live != nil {
			cs = fake.NewClientset(tc.live)
		}
		eng.kube = &kube.Client{Kube: cs}
		if err := eng.keepRegistryGate(t.Context()); err != nil {
			t.Fatal(err)
		}
		objs, err := eng.renderComponent(eng.components["registry"])
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, o := range objs {
			if o.GetKind() != "Deployment" {
				continue
			}
			containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
			for _, c := range containers {
				if c := c.(map[string]interface{}); c["name"] == "gate" {
					got = c["image"].(string)
				}
			}
		}
		if got != tc.image {
			t.Errorf("%s: the gate runs %q, want %q", what, got, tc.image)
		}
	}
}

// An install looks for the gate before it changes anything, and changes
// nothing when it cannot tell.
func TestAnInstallThatCannotReadTheRegistryStops(t *testing.T) {
	eng, err := New(nil, Options{Profile: "local", Version: "dev", Vars: map[string]string{VarDomain: "example.test"}, Reporter: &quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	cs := fake.NewClientset()
	cs.PrependReactor("get", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no answer")
	})
	eng.kube = &kube.Client{Kube: cs}
	if err := eng.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "read the registry: no answer") {
		t.Errorf("Apply: %v", err)
	}
}

// What an operator says of the gate holds in the runs after: every profile
// has the setting, which is what the install record keeps.
func TestTheGateSettingIsRecorded(t *testing.T) {
	for _, profile := range []string{"aws", "local", "oci"} {
		eng, err := New(nil, Options{Profile: profile, Version: "v1.9.0", Vars: map[string]string{VarDomain: "example.test", VarRegistryGate: "false"}, Reporter: &quiet{}})
		if err != nil {
			t.Fatal(err)
		}
		if got := eng.overrides()[VarRegistryGate]; got != "false" {
			t.Errorf("%s: recorded %q", profile, got)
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
