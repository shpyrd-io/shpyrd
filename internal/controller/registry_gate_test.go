package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/install"
	"github.com/shpyrd-io/shpyrd/pkg/registry"
	"github.com/shpyrd-io/shpyrd/pkg/registrygate"
)

const gateHost = "10.96.0.50:5000"

type gateKit struct {
	r   *AppReconciler
	c   client.Client
	app *shpyrdv1.App
	so  scopeOutcome
	key []byte
}

// newGateKit is a project beside the platform's own registry, with two
// replicas and no gate yet.
func newGateKit(t *testing.T) *gateKit {
	t.Helper()
	k := &gateKit{app: sampleApp("shop"), key: []byte(strings.Repeat("k", registrygate.MinKey))}
	k.app.Status.Releases = []shpyrdv1.Release{{Number: 1, Image: "old.example.test/ns/shop@sha256:1"}}
	system := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shpyrd-system"}, Type: corev1.SecretTypeDockerConfigJson, Data: data}
	}
	k.r, k.c = newTestReconciler(t, k.app,
		system("shpyrd-registry", map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"` + gateHost + `":{"username":"shpyrd","password":"platform-secret"},"old.example.test":{"auth":"eDp5"},"unused.example.test":{"auth":"eDp5"}}}`)}),
		system(install.RegistryProjectKeyName, map[string][]byte{install.RegistryProjectKey: k.key}),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: registryDeploymentName, Namespace: "shpyrd-system"}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)}})
	k.r.Config.RegistrySecret, k.r.Config.RegistryDeletes = "shpyrd-registry", true
	k.so.scope.Record = imagescope.NewRecord("k1", "shop")
	return k
}

// registry sets the containers of the registry's pod and how many replicas
// run them.
func (k *gateKit) registry(t *testing.T, updated int32, containers ...string) *appsv1.Deployment {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := k.c.Get(t.Context(), types.NamespacedName{Namespace: "shpyrd-system", Name: registryDeploymentName}, dep); err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers = nil
	for _, c := range containers {
		dep.Spec.Template.Spec.Containers = append(dep.Spec.Template.Spec.Containers, corev1.Container{Name: c})
	}
	if err := k.c.Update(t.Context(), dep); err != nil {
		t.Fatal(err)
	}
	dep.Status = appsv1.DeploymentStatus{Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: updated, ObservedGeneration: dep.Generation}
	if err := k.c.Status().Update(t.Context(), dep); err != nil {
		t.Fatal(err)
	}
	return dep.DeepCopy()
}

func (k *gateKit) reconcile(t *testing.T) {
	t.Helper()
	if err := k.r.reconcileRegistryCredentials(t.Context(), k.app, k.so); err != nil {
		t.Fatal(err)
	}
}

// holds says whose credential the project's namespace has: "", "platform",
// or the user name when it is a project's.
func (k *gateKit) holds(t *testing.T) string {
	t.Helper()
	sec := &corev1.Secret{}
	if err := k.c.Get(t.Context(), types.NamespacedName{Namespace: k.app.Namespace, Name: "shpyrd-registry"}, sec); err != nil {
		if apierrors.IsNotFound(err) {
			return ""
		}
		t.Fatal(err)
	}
	c := registry.FromDockerConfig(gateHost, sec.Data[corev1.DockerConfigJsonKey])
	if strings.Contains(string(sec.Data[corev1.DockerConfigJsonKey]), "platform-secret") {
		return "platform"
	}
	if user, password, err := registrygate.Credential(k.key, k.so.scope.Record); err != nil || c.Username != user || c.Password != password {
		t.Errorf("the project holds %q, which is not its own credential (%v)", c.Username, err)
	}
	return c.Username
}

func TestAProjectsCredentialFollowsTheGate(t *testing.T) {
	k := newGateKit(t)
	own, _, _ := registrygate.Credential(k.key, k.so.scope.Record)
	is := func(when, want string) {
		t.Helper()
		k.reconcile(t)
		if got := k.holds(t); got != want {
			t.Errorf("%s: holds %q, want %q", when, got, want)
		}
	}
	k.registry(t, 2, "registry")
	is("without the gate", "platform")
	k.registry(t, 1, "registry", "gate")
	is("one replica has the gate", "platform")
	k.registry(t, 2, "registry", "gate")
	is("every replica has it", own)
	k.registry(t, 0, "registry", "gate")
	is("the registry is changed again", own)
	k.registry(t, 2, "registry")
	is("the gate was taken out", "platform")

	// A project made while the registry changes never has the platform's.
	k = newGateKit(t)
	k.registry(t, 1, "registry", "gate")
	is("made during the change", own)

	// A registry the platform does not run has no gate, whatever is there.
	k = newGateKit(t)
	k.r.Config.RegistryDeletes = false
	k.registry(t, 2, "registry", "gate")
	is("another registry", "platform")
}

// The credential for a registry used before stays with a project that had it
// while a release of the project's is there; no other goes along.
func TestAProjectKeepsOnlyTheRegistriesItsImagesAreOn(t *testing.T) {
	k := newGateKit(t)
	k.registry(t, 2, "registry")
	k.reconcile(t)
	k.registry(t, 2, "registry", "gate")
	hosts := func() string {
		t.Helper()
		k.reconcile(t)
		sec := &corev1.Secret{}
		if err := k.c.Get(t.Context(), types.NamespacedName{Namespace: k.app.Namespace, Name: "shpyrd-registry"}, sec); err != nil {
			t.Fatal(err)
		}
		var cfg struct{ Auths map[string]json.RawMessage }
		if err := json.Unmarshal(sec.Data[corev1.DockerConfigJsonKey], &cfg); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range []string{gateHost, "old.example.test", "unused.example.test"} {
			if _, ok := cfg.Auths[h]; ok {
				out = append(out, h)
			}
		}
		return strings.Join(out, " ")
	}
	if got := hosts(); got != gateHost+" old.example.test" {
		t.Errorf("registries = %s", got)
	}
	k.app.Status.Releases = nil
	if got := hosts(); got != gateHost {
		t.Errorf("after its releases there are gone: %s", got)
	}
	// Whoever did not have it does not get it by naming an image there.
	k.app.Spec.Image, k.app.Status.Image = "old.example.test/anything:x", "old.example.test/anything:x"
	k.app.Status.Releases = []shpyrdv1.Release{{Number: 2, Image: "old.example.test/anything:x"}}
	if got := hosts(); got != gateHost {
		t.Errorf("by naming an image there: %s", got)
	}
}

// The registry of the build cache is every project's, when it is another.
func TestAProjectReachesTheRegistryOfTheBuildCache(t *testing.T) {
	for _, cache := range []string{"unused.example.test", "unused.example.test/cache"} {
		k := newGateKit(t)
		k.r.Config.BuildCacheRegistry = cache
		k.registry(t, 2, "registry", "gate")
		k.reconcile(t)
		sec := &corev1.Secret{}
		if err := k.c.Get(t.Context(), types.NamespacedName{Namespace: k.app.Namespace, Name: "shpyrd-registry"}, sec); err != nil {
			t.Fatal(err)
		}
		if got := string(sec.Data[corev1.DockerConfigJsonKey]); !strings.Contains(got, "unused.example.test") || strings.Contains(got, "old.example.test") {
			t.Errorf("%s: registries = %s", cache, got)
		}
	}
}

// An app in maintenance, and one that waits for a resource, are given their
// credential like any other: their instances start later.
func TestAnAppThatIsHeldBackGetsItsCredential(t *testing.T) {
	RegisterBinder("Postgres", fakeBinder{})
	t.Cleanup(func() { delete(binders, "Postgres") })
	for what, hold := range map[string]func(*shpyrdv1.App){
		"maintenance": func(a *shpyrdv1.App) { a.Annotations = map[string]string{shpyrdv1.AnnotationMaintenance: "paused"} },
		"a resource":  func(a *shpyrdv1.App) { a.Spec.Bindings = []shpyrdv1.Binding{{Kind: "Postgres", Name: "slow"}} },
	} {
		k := newGateKit(t)
		k.registry(t, 2, "registry")
		k.reconcile(t)
		k.registry(t, 2, "registry", "gate")
		hold(k.app)
		rec, err := k.r.ownRecord(k.app)
		if err != nil {
			t.Fatal(err)
		}
		k.so.scope.Record = rec
		refresh := time.Duration(0)
		if _, err := k.r.reconcileApp(t.Context(), k.app, &refresh); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if got := k.holds(t); !registrygate.IsProject(got) {
			t.Errorf("%s: holds %q", what, got)
		}
	}
}

// Which repositories are the project's may not be known: it does not keep
// the platform's credential, and does not lose its own.
func TestAProjectWithoutKnownRepositoriesHasNotThePlatforms(t *testing.T) {
	k := newGateKit(t)
	k.registry(t, 2, "registry")
	k.reconcile(t)
	k.registry(t, 2, "registry", "gate")
	// The next try may know: its instances go on pulling until then.
	k.so.err = errors.New("the namespace changed meanwhile")
	k.reconcile(t)
	if got := k.holds(t); got != "platform" {
		t.Errorf("before the next try: holds %q", got)
	}
	k.so.err = fmt.Errorf("read: %w", imagescope.ErrRecord)
	k.reconcile(t)
	if got := k.holds(t); got != "" {
		t.Errorf("with a record nobody can read: holds %q", got)
	}
	k.registry(t, 2, "registry")
	k.reconcile(t)
	k.registry(t, 2, "registry", "gate")
	k.so.err = errScopeRecorded
	k.reconcile(t)
	if got := k.holds(t); got != "" {
		t.Errorf("holds %q", got)
	}
	k.reconcile(t)
	if got := k.holds(t); got != "" {
		t.Errorf("then %q", got)
	}
	k.so.err = nil
	k.reconcile(t)
	k.so.err = errors.New("the namespace could not be read")
	k.reconcile(t)
	if got := k.holds(t); !registrygate.IsProject(got) {
		t.Errorf("its own was taken: %q", got)
	}
}

func TestWithoutTheKeyNoCredentialIsWritten(t *testing.T) {
	k := newGateKit(t)
	k.registry(t, 2, "registry", "gate")
	if err := k.c.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: install.RegistryProjectKeyName, Namespace: "shpyrd-system"}}); err != nil {
		t.Fatal(err)
	}
	if err := k.r.reconcileRegistryCredentials(t.Context(), k.app, k.so); err == nil {
		t.Error("no error without the key")
	}
	if got := k.holds(t); got != "" {
		t.Errorf("holds %q", got)
	}
}

// Every App is asked again when the gate is there on every replica, when it
// is gone, and when the key changes.
func TestTheGateAndTheKeyReachEveryApp(t *testing.T) {
	k := newGateKit(t)
	without := k.registry(t, 2, "registry")
	rolling := k.registry(t, 1, "registry", "gate")
	ready := k.registry(t, 2, "registry", "gate")
	other := ready.DeepCopy()
	other.Name = "another"
	for what, tc := range map[string]struct {
		was, is *appsv1.Deployment
		want    bool
	}{
		"begins": {without, rolling, false}, "is there": {rolling, ready, true}, "stays": {ready, ready, false},
		"changes": {ready, rolling, false}, "is gone": {ready, without, true}, "another Deployment": {rolling, other, false},
	} {
		if got := registryGateChanged.Update(event.UpdateEvent{ObjectOld: tc.was, ObjectNew: tc.is}); got != tc.want {
			t.Errorf("the gate %s: %v", what, got)
		}
	}
	if reqs := k.r.registryToApps(context.Background(), ready); len(reqs) != 1 || reqs[0].Name != "shop" {
		t.Errorf("the registry -> %v", reqs)
	}
	elsewhere := ready.DeepCopy()
	elsewhere.Namespace = "app-shop"
	if reqs := k.r.registryToApps(context.Background(), elsewhere); len(reqs) != 0 {
		t.Errorf("a project's Deployment of that name -> %v", reqs)
	}
	for ns, want := range map[string]int{"shpyrd-system": 1, "app-shop": 0} {
		if reqs := k.r.secretToApps(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: install.RegistryProjectKeyName, Namespace: ns}}); len(reqs) != want {
			t.Errorf("the key in %s -> %v", ns, reqs)
		}
	}
}

// A replica from before the gate answers until it is gone, and a change
// Kubernetes has not acted on says nothing of the replicas yet.
func TestTheGateIsReadyOnlyWithoutOlderReplicas(t *testing.T) {
	dep := func(change func(*appsv1.Deployment)) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Generation: 4}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)}}
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "registry"}, {Name: "gate"}}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 4, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2}
		change(d)
		return d
	}
	for what, tc := range map[string]struct {
		change func(*appsv1.Deployment)
		want   gateState
	}{
		"done":                 {func(*appsv1.Deployment) {}, gateReady},
		"not acted on yet":     {func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 3 }, gateChanging},
		"an older one is left": {func(d *appsv1.Deployment) { d.Status.Replicas = 3 }, gateChanging},
		"one is not ready":     {func(d *appsv1.Deployment) { d.Status.ReadyReplicas = 1 }, gateChanging},
		"scaled to none": {func(d *appsv1.Deployment) {
			d.Spec.Replicas, d.Status = ptr.To[int32](0), appsv1.DeploymentStatus{ObservedGeneration: 4}
		}, gateChanging},
	} {
		if got := gateOf(dep(tc.change)); got != tc.want {
			t.Errorf("%s: %v, want %v", what, got, tc.want)
		}
	}
}
