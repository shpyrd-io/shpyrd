package install

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/shpyrd-io/shpyrd/pkg/kube"
)

const kindCorefile = `.:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }
    prometheus :9153
    forward . /etc/resolv.conf {
       max_concurrent 1000
    }
    cache 30
    loop
    reload
    loadbalance
}
`

func TestInternalNamesZoneIsAddedOnceAndFollowsTheDoor(t *testing.T) {
	first := WithInternalNames(kindCorefile, "10.96.1.2")
	if !strings.HasPrefix(first, kindCorefile) {
		t.Error("the cluster's own block must stay as it was")
	}
	if !strings.Contains(first, "internal:53 {") || !strings.Contains(first, `answer "{{ .Name }} 60 IN A 10.96.1.2"`) || !strings.Contains(first, "template IN ANY internal") {
		t.Errorf("block:\n%s", first)
	}
	// Only <project>.internal and <project>.<workspace>.internal are the
	// platform's; the rest of .internal (a node's search domain on AWS or
	// GCP) goes upstream, so a search for go.dev does not end at the door.
	block := first[strings.Index(first, internalNamesBegin):]
	if strings.Count(block, `match "^[^.]+\.([^.]+\.)?internal\.$"`) != 2 || strings.Count(block, "fallthrough") != 2 || !strings.Contains(block, "forward . /etc/resolv.conf") {
		t.Errorf("the templates must match one or two labels, fall through and forward the rest:\n%s", block)
	}
	if again := WithInternalNames(first, "10.96.1.2"); again != first {
		t.Errorf("applying the same address must change nothing:\n%s", again)
	}
	moved := WithInternalNames(first, "10.96.7.7")
	if strings.Count(moved, "internal:53 {") != 1 || !strings.Contains(moved, "10.96.7.7") || strings.Contains(moved, "10.96.1.2") {
		t.Errorf("a new address replaces the block, not adds one:\n%s", moved)
	}
}

func TestInternalNamesHookWritesCoreDNS(t *testing.T) {
	cs := kubefake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"}, Data: map[string]string{"Corefile": kindCorefile}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-controller", Namespace: "ingress-nginx"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}},
	)
	rep := &stepReporter{}
	e := &Engine{kube: &kube.Client{Kube: cs}, rep: rep}
	c := &Component{Name: "shpyrd"}
	ctx := context.Background()
	if err := internalNamesDNSHook(ctx, e, c); err != nil {
		t.Fatal(err)
	}
	cm, _ := cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
	if !strings.Contains(cm.Data["Corefile"], "IN A 10.96.0.9") {
		t.Errorf("one front door: its address\n%s", cm.Data["Corefile"])
	}
	// An internal controller takes precedence once it is there.
	if _, err := cs.CoreV1().Services("ingress-nginx-internal").Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-internal-controller", Namespace: "ingress-nginx-internal"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := internalNamesDNSHook(ctx, e, c); err != nil {
		t.Fatal(err)
	}
	cm, _ = cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
	if !strings.Contains(cm.Data["Corefile"], "IN A 10.96.0.10") || strings.Contains(cm.Data["Corefile"], "10.96.0.9") {
		t.Errorf("the internal door:\n%s", cm.Data["Corefile"])
	}
	// No CoreDNS: a line for the operator, no error.
	none := kubefake.NewSimpleClientset(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-controller", Namespace: "ingress-nginx"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}})
	rep.steps = nil
	e.kube = &kube.Client{Kube: none}
	if err := internalNamesDNSHook(ctx, e, c); err != nil {
		t.Fatal(err)
	}
	if len(rep.steps) != 1 || !strings.Contains(rep.steps[0], "no coredns ConfigMap") || !strings.Contains(rep.steps[0], "10.96.0.9") {
		t.Errorf("steps = %v", rep.steps)
	}
}

// A provider's Corefile, which it puts back as it was whenever it likes,
// imports the server blocks of coredns-custom: the zone goes there.
func TestInternalNamesGoWhereTheProviderLeavesThem(t *testing.T) {
	const other = "example.org:53 {\n    forward . 10.0.0.53\n}\n"
	for name, line := range map[string]string{"relative": "import custom/*.server", "absolute": "import /etc/coredns/custom/*.server"} {
		t.Run(name, func(t *testing.T) {
			provided := kindCorefile + line + "\n"
			for _, tc := range []struct {
				name     string
				corefile string
				custom   *corev1.ConfigMap
			}{
				{"no custom ConfigMap", provided, nil},
				{"an empty one", provided, &corev1.ConfigMap{}},
				{"one with the operator's own zone", provided, &corev1.ConfigMap{Data: map[string]string{"example.server": other}}},
				{"the block of an earlier version in the Corefile", WithInternalNames(provided, "10.96.0.9"), nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := context.Background()
					cs := kubefake.NewSimpleClientset(
						&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"}, Data: map[string]string{"Corefile": tc.corefile}},
						&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-controller", Namespace: "ingress-nginx"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}},
					)
					if tc.custom != nil {
						cm := tc.custom.DeepCopy()
						cm.Name, cm.Namespace = "coredns-custom", "kube-system"
						if err := cs.Tracker().Add(cm); err != nil {
							t.Fatal(err)
						}
					}
					rep := &stepReporter{}
					e := &Engine{kube: &kube.Client{Kube: cs}, rep: rep}
					if err := internalNamesDNSHook(ctx, e, &Component{Name: "shpyrd"}); err != nil {
						t.Fatal(err)
					}
					cm, _ := cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
					if cm.Data["Corefile"] != provided {
						t.Errorf("the provider's Corefile, without our block:\n%s", cm.Data["Corefile"])
					}
					custom, err := cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns-custom", metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					if block := custom.Data["shpyrd-internal-names.server"]; strings.Count(block, "internal:53 {") != 1 || !strings.Contains(block, "IN A 10.96.0.9") {
						t.Errorf("the zone's block:\n%s", block)
					}
					if tc.custom != nil && tc.custom.Data["example.server"] != custom.Data["example.server"] {
						t.Error("the operator's own zone must stay")
					}
					if len(rep.steps) != 1 {
						t.Errorf("steps = %v", rep.steps)
					}
					// The provider writes its Corefile again: nothing is lost,
					// and a second apply has nothing to do.
					before := len(cs.Actions())
					if err := internalNamesDNSHook(ctx, e, &Component{Name: "shpyrd"}); err != nil {
						t.Fatal(err)
					}
					for _, a := range cs.Actions()[before:] {
						if a.GetVerb() != "get" {
							t.Errorf("a second apply wrote: %s %s", a.GetVerb(), a.GetResource().Resource)
						}
					}
				})
			}
		})
	}
}

// If the custom file cannot be written, the zone is in neither place, never
// in both: CoreDNS would not start.
func TestInternalNamesAreNeverInBothPlaces(t *testing.T) {
	ctx := context.Background()
	cs := kubefake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"}, Data: map[string]string{"Corefile": WithInternalNames(kindCorefile+"import custom/*.server\n", "10.96.0.9")}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-controller", Namespace: "ingress-nginx"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}},
	)
	cs.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no")
	})
	e := &Engine{kube: &kube.Client{Kube: cs}, rep: &stepReporter{}}
	if err := internalNamesDNSHook(ctx, e, &Component{Name: "shpyrd"}); err == nil {
		t.Fatal("the apply must fail")
	}
	cm, _ := cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
	if strings.Contains(cm.Data["Corefile"], "internal:53") {
		t.Errorf("Corefile:\n%s", cm.Data["Corefile"])
	}
}
