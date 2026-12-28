package install

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/shpyrd-io/shpyrd/pkg/kube"
)

// caller is who opens a connection: a pod of a namespace, or, without
// one, a machine.
type caller struct {
	namespace map[string]string // its labels, nil = not a pod
	addr      string
}

// admits reads a policy as a cluster's network does.
func admits(t *testing.T, o *unstructured.Unstructured, c caller, port int32) bool {
	t.Helper()
	var np networkingv1.NetworkPolicy
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &np); err != nil {
		t.Fatal(err)
	}
	if len(np.Spec.PodSelector.MatchLabels)+len(np.Spec.PodSelector.MatchExpressions) > 0 {
		t.Fatal("the policy leaves pods of the namespace out")
	}
	addr := netip.MustParseAddr(c.addr)
	for _, rule := range np.Spec.Ingress {
		onPort := len(rule.Ports) == 0
		for _, p := range rule.Ports {
			onPort = onPort || p.Port.IntVal == port
		}
		from := len(rule.From) == 0
		for _, peer := range rule.From {
			if peer.IPBlock != nil && netip.MustParsePrefix(peer.IPBlock.CIDR).Contains(addr) {
				in := true
				for _, x := range peer.IPBlock.Except {
					in = in && !netip.MustParsePrefix(x).Contains(addr)
				}
				from = from || in
			}
			if peer.NamespaceSelector != nil && c.namespace != nil {
				sel, err := metav1.LabelSelectorAsSelector(peer.NamespaceSelector)
				if err != nil {
					t.Fatal(err)
				}
				from = from || sel.Matches(labels.Set(c.namespace))
			}
		}
		if onPort && from {
			return true
		}
	}
	return false
}

// What serves the platform alone answers its namespaces, the nodes and the
// Kubernetes API, and no project (shpyrd-spec-014).
func TestPlatformServicesRefuseProjects(t *testing.T) {
	vars := map[string]string{VarPodCIDR: "10.0.4.0/22"}
	project := caller{map[string]string{"kubernetes.io/metadata.name": "p-1", "shpyrd.io/project": "shop"}, "10.0.5.7"}
	platform := caller{map[string]string{"kubernetes.io/metadata.name": "ingress-nginx"}, "10.0.5.8"}
	machine := caller{nil, "10.0.1.45"}
	for ns, tc := range map[string]struct{ closed, open []int32 }{
		"monitoring":   {[]int32{9090, 8080, 8081, 10901, 10902}, []int32{10250}},
		"opencost":     {[]int32{9003, 8081}, nil},
		"keda":         {[]int32{8080, 9090, 2223, 8443, 8081, 9666}, []int32{9443, 6443}},
		"cert-manager": {[]int32{9402, 9403, 6080}, []int32{10250, 6443}},
	} {
		np, err := platformDoor(ns, vars)
		if err != nil || np == nil {
			t.Fatalf("%s: %v %v", ns, np, err)
		}
		if np.GetNamespace() != ns {
			t.Errorf("%s: written in %s", ns, np.GetNamespace())
		}
		for _, port := range tc.closed {
			if admits(t, np, project, port) {
				t.Errorf("%s:%d answers a project", ns, port)
			}
			if !admits(t, np, platform, port) || !admits(t, np, machine, port) {
				t.Errorf("%s:%d refuses the platform or a node", ns, port)
			}
		}
		for _, port := range tc.open {
			if !admits(t, np, project, port) {
				t.Errorf("%s:%d is closed to an address of the pods' range", ns, port)
			}
		}
	}
	for what, tc := range map[string]struct {
		ns   string
		vars map[string]string
	}{"a namespace that serves projects": {"ingress-nginx", vars}, "an unknown range": {"keda", map[string]string{}}} {
		if np, err := platformDoor(tc.ns, tc.vars); err != nil || np != nil {
			t.Errorf("%s: %v %v", what, np, err)
		}
	}
}

func TestTheRangesProjectsDoNotReachAreRanges(t *testing.T) {
	for list, ok := range map[string]bool{
		"": true, "10.0.1.0/24": true, "10.0.1.0/24, 10.0.2.0/24": true,
		"10.0.1.0": false, "10.0.1.7/24": false, "0.0.0.0/0": false, "fd00::/8": false, "10.0.1.0/24,nodes": false,
	} {
		_, err := New(nil, Options{Profile: "oci", Vars: map[string]string{VarDomain: "example.com", VarBlockedCIDRs: list}, Reporter: &quiet{}})
		if (err == nil) != ok {
			t.Errorf("%q: %v", list, err)
		}
	}
	if got := strings.Join(BlockedCIDRs("10.0.1.0/24, 10.0.2.0/24,"), " "); got != "10.0.1.0/24 10.0.2.0/24" {
		t.Errorf("ranges = %s", got)
	}
}

// Every component of such a namespace writes the policy, before it
// installs anything, and an export carries it once.
func TestTheDoorIsClosedBeforeTheComponentRuns(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion, networkingv1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), meta.RESTScopeRoot)
	mapper.Add(networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"), meta.RESTScopeNamespace)
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	var wrote []string
	dyn.PrependReactor("patch", "*", func(a ktesting.Action) (bool, runtime.Object, error) {
		p := a.(ktesting.PatchAction)
		wrote = append(wrote, p.GetResource().Resource+" "+p.GetNamespace()+"/"+p.GetName())
		obj := &unstructured.Unstructured{}
		return true, obj, json.Unmarshal(p.GetPatch(), &obj.Object)
	})
	k := &kube.Client{Kube: fake.NewClientset(), Mapper: mapper, Dynamic: dyn, Namespace: "shpyrd-system"}
	e := &Engine{kube: k, rep: &stepLog{}, tree: fstest.MapFS{}, applier: &applier{kube: k}, vars: map[string]string{VarPodCIDR: "10.0.4.0/22"}}
	for _, ns := range []string{"keda", "ingress-nginx"} {
		if err := e.applyComponent(context.Background(), &Component{Name: "x", Namespace: ns, Timeout: metav1Duration{Duration: time.Minute}}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := strings.Join(wrote, ", "), "namespaces /keda, networkpolicies keda/shpyrd-platform, namespaces /ingress-nginx"; got != want {
		t.Errorf("wrote %s, want %s", got, want)
	}

	e.profile = &Profile{Name: "test", Runlevels: []Runlevel{{Name: "rc3", Components: []string{"a", "b"}}}}
	e.components = map[string]*Component{"a": {Name: "a", Namespace: "keda"}, "b": {Name: "b", Namespace: "keda"}}
	dir := t.TempDir()
	if err := e.Export(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n += strings.Count(string(b), "name: shpyrd-platform")
	}
	if n != 1 {
		t.Errorf("the export carries the policy %d times", n)
	}
}
