package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/install"
	"github.com/shpyrd-io/shpyrd/pkg/kube"
)

func newTestReconciler(t *testing.T, objs ...client.Object) (*AppReconciler, client.Client) {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&shpyrdv1.App{}, &shpyrdv1.Volume{}, &shpyrdv1.Postgres{}, &shpyrdv1.Redis{}, &shpyrdv1.ObjectBucket{}).
		Build()
	r := &AppReconciler{
		ProcessTypes: func(context.Context, string) []string { return nil },
		Client:       c,
		APIReader:    c,
		Scheme:       scheme,
		Recorder:     record.NewFakeRecorder(100),
		Config:       Config{Domain: "example.test", HTTPSPort: "8443", RegistryHost: "10.96.0.50:5000", RegistryInsecure: true}.Defaults(),
	}
	return r, c
}

func runReconcile(t *testing.T, r *AppReconciler, app *shpyrdv1.App) *shpyrdv1.App {
	t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: app.Namespace, Name: app.Name}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	out := &shpyrdv1.App{}
	if err := r.Get(context.Background(), req.NamespacedName, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func markDeploymentReady(t *testing.T, c client.Client, ns, name string, replicas int32) {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, d); err != nil {
		t.Fatalf("deployment %s: %v", name, err)
	}
	d.Status.ObservedGeneration = d.Generation
	d.Status.ReadyReplicas = replicas
	d.Status.UpdatedReplicas = replicas
	d.Status.AvailableReplicas = replicas
	if err := c.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	// The instances are the ReplicaSet's the Deployment controller makes for
	// the current template.
	rs := replicaSetOf(d, d.Spec.Template.Spec.Containers[0].Image, fmt.Sprintf("ready%d", d.Generation))
	if err := c.Create(context.Background(), rs); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	rs.Status.Replicas, rs.Status.ReadyReplicas, rs.Status.AvailableReplicas = replicas, replicas, replicas
	if err := c.Status().Update(context.Background(), rs); err != nil {
		t.Fatal(err)
	}
}

func TestReconcilePinnedImage(t *testing.T) {
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "web1", Namespace: "app-web1", Generation: 1},
		Spec: shpyrdv1.AppSpec{
			Image: "ghcr.io/example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Processes: map[string]shpyrdv1.Process{
				"web":    {Replicas: ptr.To[int32](2)},
				"worker": {},
			},
		},
	}
	r, c := newTestReconciler(t, app)

	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseDeploying {
		t.Fatalf("phase = %q, want Deploying (%s)", got.Status.Phase, got.Status.Message)
	}
	if got.Status.URL != "https://web1.example.test:8443" {
		t.Errorf("url = %q", got.Status.URL)
	}
	if len(got.Status.Releases) != 1 || got.Status.Releases[0].Number != 1 {
		t.Fatalf("releases = %+v, want v1", got.Status.Releases)
	}

	// Workloads rendered as expected.
	web := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1-web"}, web); err != nil {
		t.Fatal(err)
	}
	ct := web.Spec.Template.Spec.Containers[0]
	if ct.Image != app.Spec.Image || *web.Spec.Replicas != 2 {
		t.Errorf("web deployment image/replicas wrong: %s %d", ct.Image, *web.Spec.Replicas)
	}
	if len(ct.Command) != 0 {
		t.Errorf("web must use the image entrypoint, got command %v", ct.Command)
	}
	if !hasEnv(ct.Env, "PORT", "8080") {
		t.Errorf("web must get PORT=8080, env=%v", ct.Env)
	}
	worker := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1-worker"}, worker); err != nil {
		t.Fatal(err)
	}
	if got := worker.Spec.Template.Spec.Containers[0].Command; len(got) != 1 || got[0] != "/cnb/process/worker" {
		t.Errorf("worker command = %v", got)
	}
	svc := &corev1.Service{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1-web"}, svc); err != nil {
		t.Errorf("web service missing: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1-worker"}, &corev1.Service{}); err == nil {
		t.Errorf("worker must not get a service")
	}
	ing := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1"}, ing); err != nil {
		t.Fatal(err)
	}
	// Certificates are explicit objects (RFC-0034): the Ingress names the
	// host's TLS Secret and carries no cert-manager annotation.
	if ing.Spec.Rules[0].Host != "web1.example.test" || ing.Annotations["cert-manager.io/cluster-issuer"] != "" || ing.Spec.TLS[0].SecretName != certificateSecretName(app, "web1.example.test") {
		t.Errorf("ingress host/tls wrong: %+v %+v", ing.Spec.Rules[0].Host, ing.Spec.TLS)
	}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(CertificateGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: certificateSecretName(app, "web1.example.test")}, cert); err != nil {
		t.Fatalf("certificate for the default host: %v", err)
	}
	if names, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames"); len(names) != 1 || names[0] != "web1.example.test" {
		t.Errorf("certificate dnsNames = %v", names)
	}
	// With the platform wildcard as the default certificate (RFC-0061) the
	// Ingress keeps its TLS host but carries no certificate of its own.
	wc := r.Config
	wc.WildcardTLS = true
	wcIng := ing.DeepCopy()
	wc.mutateIngress(app, wcIng, false, false)
	if wcIng.Spec.TLS[0].SecretName != "" || len(wcIng.Spec.TLS[0].Hosts) != 1 {
		t.Errorf("wildcard ingress = %+v", wcIng.Spec.TLS)
	}

	// Rollout completes -> Running.
	markDeploymentReady(t, c, "app-web1", "web1-web", 2)
	markDeploymentReady(t, c, "app-web1", "web1-worker", 1)
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseRunning {
		t.Fatalf("phase = %q (%s), want Running", got.Status.Phase, got.Status.Message)
	}
	if len(got.Status.Releases) != 1 {
		t.Errorf("a completed rollout must not add a release, got %d", len(got.Status.Releases))
	}

	// Config change -> new release, pod template hash changes.
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "web1-env", Namespace: "app-web1"}, Data: map[string][]byte{"A": []byte("1")}}
	if err := c.Create(context.Background(), sec); err != nil {
		t.Fatal(err)
	}
	before := web.Spec.Template.Annotations[shpyrdv1.AnnotationConfigHash]
	got = runReconcile(t, r, app)
	if len(got.Status.Releases) != 2 || got.Status.Releases[1].Description != "Set A config var" {
		t.Fatalf("releases after config change = %+v", got.Status.Releases)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1-web"}, web); err != nil {
		t.Fatal(err)
	}
	if web.Spec.Template.Annotations[shpyrdv1.AnnotationConfigHash] == before {
		t.Errorf("config hash annotation did not change")
	}

	// Removing a process type deletes its workloads.
	cur := &shpyrdv1.App{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1"}, cur); err != nil {
		t.Fatal(err)
	}
	delete(cur.Spec.Processes, "worker")
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, app)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-web1", Name: "web1-worker"}, &appsv1.Deployment{}); err == nil {
		t.Errorf("worker deployment should have been deleted")
	}
}

func TestReconcileSourceBuild(t *testing.T) {
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "app-src", Generation: 1},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://github.com/example/repo", Revision: "main"}, SubPath: "svc"},
		},
	}
	r, c := newTestReconciler(t, pinGit(app, testCommit))

	// First pass creates the kpack Image and reports Building.
	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseBuilding {
		t.Fatalf("phase = %q (%s), want Building", got.Status.Phase, got.Status.Message)
	}
	img := &unstructured.Unstructured{}
	img.SetGroupVersionKind(KpackImageGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-src", Name: "src"}, img); err != nil {
		t.Fatalf("kpack image: %v", err)
	}
	if tag, _, _ := unstructured.NestedString(img.Object, "spec", "tag"); tag != "10.96.0.50:5000/apps/default/src" {
		t.Errorf("tag = %q", tag)
	}
	if sub, _, _ := unstructured.NestedString(img.Object, "spec", "source", "subPath"); sub != "svc" {
		t.Errorf("subPath = %q", sub)
	}
	if len(img.GetOwnerReferences()) != 1 || img.GetOwnerReferences()[0].Name != "src" {
		t.Errorf("kpack image must be owned by the app")
	}

	// kpack finishes a build.
	_ = unstructured.SetNestedField(img.Object, "10.96.0.50:5000/apps/default/src@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "status", "latestImage")
	_ = unstructured.SetNestedField(img.Object, "src-build-1", "status", "latestBuildRef")
	_ = unstructured.SetNestedField(img.Object, int64(img.GetGeneration()), "status", "observedGeneration")
	_ = unstructured.SetNestedSlice(img.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}}, "status", "conditions")
	if err := c.Update(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseDeploying {
		t.Fatalf("phase = %q (%s), want Deploying", got.Status.Phase, got.Status.Message)
	}
	if got.Status.Image == "" || got.Status.LatestBuild != "src-build-1" {
		t.Errorf("status image/build not recorded: %+v", got.Status)
	}
	if len(got.Status.Releases) != 1 {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	markDeploymentReady(t, c, "app-src", "src-web", 1)
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseRunning {
		t.Fatalf("phase = %q (%s), want Running", got.Status.Phase, got.Status.Message)
	}

	// A failing rebuild keeps the old release running but surfaces Failed.
	_ = unstructured.SetNestedSlice(img.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "False", "message": "detect failed"}}, "status", "conditions")
	if err := c.Update(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || got.Status.Image == "" {
		t.Fatalf("phase = %q image=%q, want Failed with image kept", got.Status.Phase, got.Status.Image)
	}
}

// kpack can run a Build its Image does not name: the status update that
// sets latestBuildRef lost to a conflict is not made again until the Build
// ends. The App names the Build in progress anyway, so a deploy waiting for
// its build sees it start (the end-to-end "no build started within 3m").
func TestRunningKpackBuildIsTheLatest(t *testing.T) {
	ctx := context.Background()
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "app-src", Generation: 1},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://github.com/example/repo", Revision: "main"}},
		},
	}
	r, c := newTestReconciler(t, pinGit(app, testCommit))
	runReconcile(t, r, app)
	img := &unstructured.Unstructured{}
	img.SetGroupVersionKind(KpackImageGVK)
	if err := c.Get(ctx, types.NamespacedName{Namespace: "app-src", Name: "src"}, img); err != nil {
		t.Fatal(err)
	}
	build := func(n int) {
		t.Helper()
		b := &unstructured.Unstructured{}
		b.SetGroupVersionKind(KpackBuildGVK)
		b.SetNamespace("app-src")
		b.SetName(fmt.Sprintf("src-build-%d", n))
		b.SetLabels(map[string]string{"image.kpack.io/image": "src", "image.kpack.io/buildNumber": fmt.Sprint(n)})
		if err := c.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	running := func(ref string) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(img), img); err != nil {
			t.Fatal(err)
		}
		if ref == "" {
			unstructured.RemoveNestedField(img.Object, "status", "latestBuildRef")
		} else {
			_ = unstructured.SetNestedField(img.Object, ref, "status", "latestBuildRef")
		}
		_ = unstructured.SetNestedField(img.Object, int64(img.GetGeneration()), "status", "observedGeneration")
		_ = unstructured.SetNestedSlice(img.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "Unknown", "reason": "BuildRunning", "message": "Container export waiting"}}, "status", "conditions")
		if err := c.Update(ctx, img); err != nil {
			t.Fatal(err)
		}
	}

	// The first build runs and the Image names none.
	build(1)
	running("")
	if got := runReconcile(t, r, app); got.Status.LatestBuild != "src-build-1" {
		t.Errorf("first build: latestBuild = %q, want src-build-1", got.Status.LatestBuild)
	}
	// A second build runs and the Image still names the first.
	build(2)
	running("src-build-1")
	if got := runReconcile(t, r, app); got.Status.LatestBuild != "src-build-2" {
		t.Errorf("second build: latestBuild = %q, want src-build-2", got.Status.LatestBuild)
	}
	// The Image catches up: nothing newer than what it names.
	running("src-build-2")
	if got := runReconcile(t, r, app); got.Status.LatestBuild != "src-build-2" {
		t.Errorf("caught up: latestBuild = %q, want src-build-2", got.Status.LatestBuild)
	}
}

func TestConfigHashStable(t *testing.T) {
	app := &shpyrdv1.App{Spec: shpyrdv1.AppSpec{Env: []corev1.EnvVar{{Name: "B", Value: "2"}, {Name: "A", Value: "1"}}}}
	sec := &corev1.Secret{Data: map[string][]byte{"Y": []byte("y"), "X": []byte("x")}}
	sz := map[string]string{"web": "shared-s"}
	h1 := configHash(app, sec, sz, nil, nil)
	app.Spec.Env[0], app.Spec.Env[1] = app.Spec.Env[1], app.Spec.Env[0]
	if h2 := configHash(app, sec, sz, nil, nil); h1 != h2 {
		t.Errorf("hash must not depend on env order: %s != %s", h1, h2)
	}
	sec.Data["X"] = []byte("changed")
	if h3 := configHash(app, sec, sz, nil, nil); h3 == h1 {
		t.Errorf("hash must change with secret values")
	}
	if h4 := configHash(app, sec, map[string]string{"web": "shared-m"}, nil, nil); h4 == configHash(app, sec, sz, nil, nil) {
		t.Errorf("hash must change with sizes")
	}
	if got := describeSizeChange(map[string]string{"web": "shared-s", "worker": "shared-s"}, map[string]string{"web": "shared-m", "worker": "shared-s"}); got != "Resize web to shared-m" {
		t.Errorf("describeSizeChange = %q", got)
	}
	if len(h1) != 12 {
		t.Errorf("hash length = %d", len(h1))
	}
}

func hasEnv(env []corev1.EnvVar, name, value string) bool {
	for _, e := range env {
		if e.Name == name && e.Value == value {
			return true
		}
	}
	return false
}

func TestReconcileRollbackNote(t *testing.T) {
	imgA := "10.96.0.50:5000/apps/default/rb@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgB := "10.96.0.50:5000/apps/default/rb@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{
			Name: "rb", Namespace: "app-rb", Generation: 3,
			Annotations: map[string]string{shpyrdv1.AnnotationReleaseNote: "Rollback to v1"},
		},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: "main"}},
			Image:  imgA, // pinned by rollback; source kept
		},
		Status: shpyrdv1.AppStatus{Releases: []shpyrdv1.Release{
			{Number: 1, Image: imgA, Description: "Initial deploy", Source: "aaaa11112222"},
			{Number: 2, Image: imgB, Description: "Deploy", Source: "bbbb33334444"},
		}},
	}
	r, c := newTestReconciler(t, app)
	got := runReconcile(t, r, app)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].Description != "Rollback to v1" || got.Status.Releases[2].Image != imgA {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	// The rollback release describes the code of the image it pins, and so
	// does REVISION in the instances.
	if got.Status.Releases[2].Source != "aaaa11112222" {
		t.Errorf("rollback release source = %q, want v1's", got.Status.Releases[2].Source)
	}
	web := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-rb", Name: "rb-web"}, web); err != nil {
		t.Fatal(err)
	}
	if env := web.Spec.Template.Spec.Containers[0].Env; !hasEnv(env, "REVISION", "aaaa11112222") || !hasEnv(env, "SHPYRD_REVISION", "aaaa11112222") {
		t.Errorf("REVISION must follow the rolled-back release, env=%v", env)
	}
	if got.Annotations[shpyrdv1.AnnotationReleaseNote] != "" {
		t.Errorf("release note must be cleared after the status is written")
	}
	// A second pass must not add another release nor change the description.
	got = runReconcile(t, r, app)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].Description != "Rollback to v1" {
		t.Fatalf("second pass changed releases: %+v", got.Status.Releases)
	}
}

func TestRollbackRestoresConfigAndDefaultResources(t *testing.T) {
	img := "10.96.0.50:5000/apps/default/cfg@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "app-cfg", Generation: 1},
		Spec:       shpyrdv1.AppSpec{Image: img},
	}
	env := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cfg-env", Namespace: "app-cfg"}, Data: map[string][]byte{"GREETING": []byte("v1 value")}}
	r, c := newTestReconciler(t, app, env)

	// v1 with GREETING=v1 value; the release snapshot must exist.
	got := runReconcile(t, r, app)
	if len(got.Status.Releases) != 1 {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	snap := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-cfg", Name: "cfg-release-v1"}, snap); err != nil {
		t.Fatalf("snapshot v1 missing: %v", err)
	}
	if string(snap.Data["GREETING"]) != "v1 value" || snap.Labels[shpyrdv1.LabelRelease] != "1" {
		t.Errorf("snapshot content = %v labels=%v", snap.Data, snap.Labels)
	}

	// Default size applied to the container.
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-cfg", Name: "cfg-web"}, d); err != nil {
		t.Fatal(err)
	}
	res := d.Spec.Template.Spec.Containers[0].Resources
	if res.Requests.Cpu().String() != "31m" || res.Limits.Cpu().String() != "500m" || res.Limits.Memory().String() != "64Mi" {
		t.Errorf("default (shared-s) resources = %+v", res)
	}
	// The status reports the size's CPU (the ceiling), not the share requested.
	if ps := got.Status.Processes["web"]; ps.Size != "shared-s" || ps.CPU != "500m" || ps.Memory != "64Mi" {
		t.Errorf("process status size = %+v", ps)
	}

	// Config change -> v2.
	env.Data["GREETING"] = []byte("v2 value")
	if err := c.Update(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if len(got.Status.Releases) != 2 {
		t.Fatalf("releases after config change = %+v", got.Status.Releases)
	}

	// Rollback to v1: same build, config must be restored -> v3.
	cur := &shpyrdv1.App{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-cfg", Name: "cfg"}, cur); err != nil {
		t.Fatal(err)
	}
	cur.Annotations = map[string]string{shpyrdv1.AnnotationRollbackTo: "1", shpyrdv1.AnnotationReleaseNote: "Rollback to v1"}
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].Description != "Rollback to v1" {
		t.Fatalf("releases after rollback = %+v", got.Status.Releases)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-cfg", Name: "cfg-env"}, env); err != nil {
		t.Fatal(err)
	}
	if string(env.Data["GREETING"]) != "v1 value" {
		t.Errorf("config not restored: %v", env.Data)
	}
	if got.Annotations[shpyrdv1.AnnotationRollbackTo] != "" || got.Annotations[shpyrdv1.AnnotationReleaseNote] != "" {
		t.Errorf("annotations must be consumed: %v", got.Annotations)
	}
	if got.Status.Releases[2].ConfigHash != got.Status.Releases[0].ConfigHash {
		t.Errorf("v3 must carry v1's config hash")
	}
}

func TestDescribeConfigChangeAndSummary(t *testing.T) {
	prev := map[string][]byte{"A": []byte("1"), "B": []byte("2"), "C": []byte("3")}
	cur := map[string][]byte{"A": []byte("1"), "B": []byte("changed"), "D": []byte("4")}
	if got := describeConfigChange(prev, cur); got != "Set B, D, Remove C config vars" {
		t.Errorf("describeConfigChange = %q", got)
	}
	if got := describeConfigChange(prev, prev); got != "Config change" {
		t.Errorf("no diff = %q", got)
	}
	ready, msg := summarizeProcesses(map[string]shpyrdv1.ProcessStatus{
		"web":    {Desired: 3, Ready: 3, Updated: 1},
		"worker": {Desired: 2, Ready: 2, Updated: 2},
	})
	if ready || msg != "web 1/3 updated · worker 2/2" {
		t.Errorf("summary = %v %q", ready, msg)
	}
}

// A registry change (RFC-0059: OCIR replaced by the in-cluster registry)
// recreates the kpack Image, whose tag is immutable.
func TestKpackImageRecreatedWhenRegistryChanges(t *testing.T) {
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "mig", Namespace: "app-mig", Generation: 1},
		Spec:       shpyrdv1.AppSpec{Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://github.com/example/repo", Revision: "main"}}},
	}
	r, c := newTestReconciler(t, pinGit(app, testCommit))
	r.Config.RegistryHost = "gru.ocir.io/ns"
	runReconcile(t, r, app)
	img := &unstructured.Unstructured{}
	img.SetGroupVersionKind(KpackImageGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-mig", Name: "mig"}, img); err != nil {
		t.Fatal(err)
	}
	if tag, _, _ := unstructured.NestedString(img.Object, "spec", "tag"); tag != "gru.ocir.io/ns/apps/default/mig" {
		t.Fatalf("tag = %q", tag)
	}
	firstUID := img.GetUID()
	// kpack's build cache claim, named after the Image and gone with it.
	cache := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "mig-cache", Namespace: "app-mig"}}
	if err := c.Create(context.Background(), cache); err != nil {
		t.Fatal(err)
	}

	// The move takes two passes: the old Image and its cache claim go
	// first (the project says so), the new Image comes once they are gone,
	// so its first build never mounts a claim about to disappear.
	r.Config.RegistryHost = "10.96.0.50:5000"
	got := runReconcile(t, r, app)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-mig", Name: "mig"}, img); !apierrors.IsNotFound(err) {
		t.Fatalf("the old Image must be gone before the new one is created: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-mig", Name: "mig-cache"}, cache); !apierrors.IsNotFound(err) {
		t.Fatalf("the old cache claim must go with the Image: %v", err)
	}
	if got.Status.Phase != shpyrdv1.PhaseBuilding || !strings.Contains(got.Status.Message, "moving") {
		t.Errorf("status during the move = %q %q", got.Status.Phase, got.Status.Message)
	}
	runReconcile(t, r, got)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-mig", Name: "mig"}, img); err != nil {
		t.Fatal(err)
	}
	if tag, _, _ := unstructured.NestedString(img.Object, "spec", "tag"); tag != "10.96.0.50:5000/apps/default/mig" {
		t.Errorf("tag after registry change = %q", tag)
	}
	if img.GetUID() == firstUID && firstUID != "" {
		t.Error("kpack Image must be recreated, not updated, when the tag changes")
	}
}

// The edge (RFC-0033): a non-public app's Ingress carries the auth_request
// annotations and gets a companion Ingress for /.shpyrd/ plus the server
// alias; a public app has none of it.
func TestEdgeObjects(t *testing.T) {
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"},
		Spec: shpyrdv1.AppSpec{
			Image:     "ghcr.io/acme/expenses:1",
			Access:    shpyrdv1.AccessAuthenticated,
			Processes: map[string]shpyrdv1.Process{"web": {Port: ptr.To[int32](8080)}},
		},
	}
	r, c := newTestReconciler(t, app)
	r.Config.SystemNamespace = "shpyrd-system"
	runReconcile(t, r, app)

	ing := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: "expenses"}, ing); err != nil {
		t.Fatal(err)
	}
	if got := ing.Annotations["nginx.ingress.kubernetes.io/auth-url"]; got != "http://shpyrd-server.shpyrd-system.svc.cluster.local/edge/auth?project=expenses&mode=authenticated" {
		t.Errorf("auth-url = %q", got)
	}
	if ing.Annotations["nginx.ingress.kubernetes.io/auth-signin"] == "" || ing.Annotations["nginx.ingress.kubernetes.io/custom-http-errors"] != "403,503" {
		t.Errorf("edge annotations = %v", ing.Annotations)
	}
	// Only nginx's own errors become the server's pages: the app's 403
	// and 503, and a sleeping app's waking page, pass through.
	if got := ing.Annotations["nginx.ingress.kubernetes.io/disable-proxy-intercept-errors"]; got != "true" {
		t.Errorf("disable-proxy-intercept-errors = %q, want true", got)
	}
	// Every header the edge can answer is overwritten or dropped by nginx,
	// so a client cannot send the gates' X-Shpyrd-Workspace or
	// X-Shpyrd-Operator to an app (RFC-0083).
	if got := ing.Annotations["nginx.ingress.kubernetes.io/auth-response-headers"]; got != "Authorization,X-Shpyrd-User,X-Shpyrd-Email,X-Shpyrd-Name,X-Shpyrd-Teams,X-Shpyrd-Roles,X-Shpyrd-Workspace,X-Shpyrd-Operator" {
		t.Errorf("auth-response-headers = %q", got)
	}
	edgeIng := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: "expenses-edge"}, edgeIng); err != nil {
		t.Fatalf("edge ingress: %v", err)
	}
	if p := edgeIng.Spec.Rules[0].HTTP.Paths[0]; p.Path != "/.shpyrd/" || p.Backend.Service.Name != EdgeServiceName || edgeIng.Annotations["nginx.ingress.kubernetes.io/auth-url"] != "" {
		t.Errorf("edge ingress rule = %+v", p)
	}
	svc := &corev1.Service{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: EdgeServiceName}, svc); err != nil || svc.Spec.Type != corev1.ServiceTypeExternalName || svc.Spec.ExternalName != "shpyrd-server.shpyrd-system.svc.cluster.local" {
		t.Errorf("edge service: %v %+v", err, svc.Spec)
	}

	// Identified: no sign-in redirect, anonymous passes.
	setAccess := func(access string) {
		t.Helper()
		cur := &shpyrdv1.App{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: "expenses"}, cur); err != nil {
			t.Fatal(err)
		}
		cur.Spec.Access = access
		if err := c.Update(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
	}
	setAccess(shpyrdv1.AccessIdentified)
	runReconcile(t, r, app)
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: "expenses"}, ing)
	if ing.Annotations["nginx.ingress.kubernetes.io/auth-signin"] != "" || !strings.Contains(ing.Annotations["nginx.ingress.kubernetes.io/auth-url"], "mode=identified") {
		t.Errorf("identified annotations = %v", ing.Annotations)
	}

	// Public: everything of the edge goes away.
	setAccess(shpyrdv1.AccessPublic)
	runReconcile(t, r, app)
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: "expenses"}, ing)
	if ing.Annotations["nginx.ingress.kubernetes.io/auth-url"] != "" {
		t.Errorf("public app must carry no auth-url: %v", ing.Annotations)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: "expenses-edge"}, edgeIng); !kerrors.IsNotFound(err) {
		t.Errorf("edge ingress should be gone: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-expenses", Name: EdgeServiceName}, svc); !kerrors.IsNotFound(err) {
		t.Errorf("edge service should be gone: %v", err)
	}
}

// Allow lists (RFC-0033 phase 5): spec.allow entries inject peer rules
// into the isolation NetworkPolicy.
func TestAllowList(t *testing.T) {
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "app-crm"},
		Spec: shpyrdv1.AppSpec{
			Image:     "ghcr.io/acme/crm:1",
			Processes: map[string]shpyrdv1.Process{"web": {Port: ptr.To[int32](8080)}},
			Allow:     []shpyrdv1.AllowEntry{{Project: "expenses"}, {Platform: "mcp"}},
		},
	}
	r, c := newTestReconciler(t, app)
	r.Config.SystemNamespace = "shpyrd-system"
	runReconcile(t, r, app)

	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-crm", Name: "shpyrd-isolation"}, np); err != nil {
		t.Fatal(err)
	}
	peers := np.Spec.Ingress[0].From
	// base: samePods + nonProject; extras: expenses namespace + shpyrd-server
	if len(peers) < 4 {
		t.Fatalf("ingress peers = %d, want >=4: %+v", len(peers), peers)
	}
	var hasExpenses, hasMCP bool
	for _, p := range peers {
		if p.NamespaceSelector != nil && p.PodSelector != nil {
			// The peer names the project and the workspace: another
			// workspace's "expenses" must not get in.
			if lv, ok := p.NamespaceSelector.MatchLabels[shpyrdv1.LabelProject]; ok && lv == "expenses" && p.NamespaceSelector.MatchLabels[shpyrdv1.LabelWorkspace] == "default" {
				hasExpenses = true
			}
			if lv, ok := p.PodSelector.MatchLabels["app.kubernetes.io/name"]; ok && lv == "shpyrd-server" {
				hasMCP = true
			}
		}
	}
	if !hasExpenses || !hasMCP {
		t.Errorf("expenses=%v mcp=%v peers=%+v", hasExpenses, hasMCP, peers)
	}
	// The caller's side: egress to the pods of its own workspace's projects
	// (the callee's ingress decides), so a Service that resolves to a pod
	// address inside the pod CIDR is not refused by the sender.
	var egressWS bool
	for _, p := range np.Spec.Egress[0].To {
		if p.NamespaceSelector != nil && p.NamespaceSelector.MatchLabels[shpyrdv1.LabelWorkspace] == "default" && p.PodSelector != nil {
			egressWS = true
		}
	}
	if !egressWS {
		t.Errorf("egress must admit the workspace's project pods: %+v", np.Spec.Egress[0].To)
	}

	// Removing all allows collapses back to the base policy.
	cur := &shpyrdv1.App{}
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "app-crm", Name: "crm"}, cur)
	cur.Spec.Allow = nil
	_ = c.Update(context.Background(), cur)
	runReconcile(t, r, cur)
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "app-crm", Name: "shpyrd-isolation"}, np)
	if len(np.Spec.Ingress[0].From) != 2 {
		t.Errorf("base peers = %d, want 2", len(np.Spec.Ingress[0].From))
	}
}

func TestInternalNameIngress(t *testing.T) {
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "app-acme-crm", Labels: map[string]string{shpyrdv1.LabelWorkspace: "acme"}},
		Spec: shpyrdv1.AppSpec{
			Image:     "ghcr.io/acme/crm:1",
			Access:    shpyrdv1.AccessPublic,
			Processes: map[string]shpyrdv1.Process{"web": {Port: ptr.To[int32](8080)}},
			Allow:     []shpyrdv1.AllowEntry{{Project: "expenses"}},
		},
	}
	r, c := newTestReconciler(t, app)
	r.Config.SystemNamespace = "shpyrd-system"
	r.Config.IngressClassInternal = "nginx-internal"
	r.Config.CABundle = "shpyrd-ca-bundle"
	runReconcile(t, r, app)

	ing := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-acme-crm", Name: "crm-internal"}, ing); err != nil {
		t.Fatalf("internal ingress: %v", err)
	}
	// On the internal front door, for the qualified name, http and https
	// with the platform CA's certificate, to the web process; the server
	// is asked about every call, by caller.
	certName := certificateSecretName(app, "crm.acme.internal")
	if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "nginx-internal" || len(ing.Spec.TLS) != 1 || ing.Spec.TLS[0].SecretName != certName || ing.Spec.TLS[0].Hosts[0] != "crm.acme.internal" {
		t.Errorf("class = %v, tls = %v", ing.Spec.IngressClassName, ing.Spec.TLS)
	}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(CertificateGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-acme-crm", Name: certName}, cert); err != nil {
		t.Fatalf("internal certificate: %v", err)
	}
	if issuer, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name"); issuer != install.CAClusterIssuer {
		t.Errorf("the internal name is signed by the platform CA, not %q", issuer)
	}
	if names, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames"); len(names) != 1 || names[0] != "crm.acme.internal" {
		t.Errorf("dnsNames = %v", names)
	}
	// Every process is given the CA to trust, by file and for Node by name.
	dep := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-acme-crm", Name: "crm-web"}, dep); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["SHPYRD_CA_FILE"] != "/etc/shpyrd/ca/ca-certificates.crt" || env["NODE_EXTRA_CA_CERTS"] != env["SHPYRD_CA_FILE"] {
		t.Errorf("CA env = %v", env)
	}
	var mounted bool
	for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == caBundleVolume && m.MountPath == "/etc/shpyrd/ca" && m.ReadOnly {
			mounted = true
		}
	}
	var volume bool
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == caBundleVolume && v.ConfigMap != nil && v.ConfigMap.Name == r.Config.CABundle && v.ConfigMap.Optional != nil && *v.ConfigMap.Optional {
			volume = true
		}
	}
	if !mounted || !volume {
		t.Errorf("CA bundle mounted = %v, volume = %v: %+v", mounted, volume, dep.Spec.Template.Spec.Volumes)
	}
	rule := ing.Spec.Rules[0]
	if rule.Host != "crm.acme.internal" || rule.HTTP.Paths[0].Backend.Service.Name != "crm-web" {
		t.Errorf("rule = %+v", rule)
	}
	ann := ing.Annotations
	if ann["nginx.ingress.kubernetes.io/auth-url"] != "http://shpyrd-server.shpyrd-system.svc.cluster.local/edge/auth?project=crm&workspace=acme&realm=service" {
		t.Errorf("auth-url = %q", ann["nginx.ingress.kubernetes.io/auth-url"])
	}
	if ann["nginx.ingress.kubernetes.io/ssl-redirect"] != "false" || ann["nginx.ingress.kubernetes.io/custom-http-errors"] != "403,503" || !strings.Contains(ann["nginx.ingress.kubernetes.io/auth-cache-key"], "$remote_addr") {
		t.Errorf("annotations = %v", ann)
	}
	for _, h := range []string{"X-Shpyrd-Service", "X-Shpyrd-Caller-Project", "X-Shpyrd-User", "X-Shpyrd-Operator"} {
		if !strings.Contains(ann["nginx.ingress.kubernetes.io/auth-response-headers"], h) {
			t.Errorf("auth-response-headers lacks %s: %q", h, ann["nginx.ingress.kubernetes.io/auth-response-headers"])
		}
	}
	// A public app has the internal name too: the allow list, not the
	// access mode, decides who calls.
	main := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-acme-crm", Name: "crm"}, main); err != nil || main.Annotations["nginx.ingress.kubernetes.io/auth-url"] != "" {
		t.Errorf("the public Ingress stays public: %v %v", err, main.Annotations)
	}

	// Without a web process there is nothing to call: the Ingress goes.
	cur := &shpyrdv1.App{}
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "app-acme-crm", Name: "crm"}, cur)
	cur.Spec.Processes = map[string]shpyrdv1.Process{"worker": {}}
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, cur)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-acme-crm", Name: "crm-internal"}, ing); !kerrors.IsNotFound(err) {
		t.Errorf("internal ingress should be gone without a web process: %v", err)
	}
}

// A rollback records the version of the release it returns to, whichever
// way it was asked for: the image is pinned and the App still names the
// newer version it was set to deploy.
func TestRollbackReleaseCarriesTheCatalogVersionOfTheReleaseItReturnsTo(t *testing.T) {
	imgA := "10.96.0.50:5000/apps/default/rb@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgB := "10.96.0.50:5000/apps/default/rb@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	commitB := "89abcdef0123456789abcdef0123456789abcdef"
	verA := &shpyrdv1.CatalogVersion{Entry: "fluxyr", Digest: "sha256:a", Commit: "0123456789abcdef0123456789abcdef01234567", Revision: "v1"}
	verB := &shpyrdv1.CatalogVersion{Entry: "fluxyr", Digest: "sha256:b", Commit: commitB, Revision: "v2"}
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{
			Name: "rb", Namespace: "app-rb", Generation: 3,
			Annotations: map[string]string{
				shpyrdv1.AnnotationReleaseNote:     "Rollback to v1",
				shpyrdv1.AnnotationCatalogEntry:    "fluxyr",
				shpyrdv1.AnnotationCatalogDigest:   "sha256:b",
				shpyrdv1.AnnotationCatalogCommit:   commitB,
				shpyrdv1.AnnotationCatalogRevision: "v2",
			},
		},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: commitB}},
			Image:  imgA,
		},
		Status: shpyrdv1.AppStatus{Releases: []shpyrdv1.Release{
			{Number: 1, Image: imgA, Source: "012345678901", Catalog: verA},
			{Number: 2, Image: imgB, Source: short(commitB), Catalog: verB},
		}},
	}
	r, _ := newTestReconciler(t, app)
	got := runReconcile(t, r, app)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].Catalog == nil || *got.Status.Releases[2].Catalog != *verA {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	got = runReconcile(t, r, app)
	if n := len(got.Status.Releases); n != 3 {
		t.Fatalf("second pass: %d releases", n)
	}
}

// The release a rollback asked for records what it returned to, in a field
// the release note cannot fill; a deploy with the same note records none.
func TestRollbackReleaseRecordsWhatItReturnedTo(t *testing.T) {
	imgA := "10.96.0.50:5000/apps/default/rb@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgB := "10.96.0.50:5000/apps/default/rb@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	history := []shpyrdv1.Release{
		{Number: 1, Image: imgA, Description: "Initial deploy", Source: "aaaa11112222"},
		{Number: 2, Image: imgB, Description: "Deploy", Source: "bbbb33334444"},
	}
	app := func(name string, annotations map[string]string) *shpyrdv1.App {
		return &shpyrdv1.App{
			ObjectMeta: metav1.ObjectMeta{Name: "rb", Namespace: "app-" + name, Generation: 3, Annotations: annotations},
			Spec: shpyrdv1.AppSpec{
				Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: "main"}},
				Image:  imgA,
			},
			Status: shpyrdv1.AppStatus{Releases: append([]shpyrdv1.Release(nil), history...)},
		}
	}
	rollback := app("rb", map[string]string{shpyrdv1.AnnotationReleaseNote: "Rollback to v1", shpyrdv1.AnnotationRollbackTo: "1"})
	r, _ := newTestReconciler(t, rollback)
	got := runReconcile(t, r, rollback)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].RollbackTo != 1 {
		t.Fatalf("the rollback release: %+v", got.Status.Releases)
	}
	// A deploy of the same image with the same words in its note.
	deploy := app("dp", map[string]string{shpyrdv1.AnnotationReleaseNote: "Rollback to v1"})
	r, _ = newTestReconciler(t, deploy)
	got = runReconcile(t, r, deploy)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].RollbackTo != 0 {
		t.Fatalf("a deploy records no rollback: %+v", got.Status.Releases)
	}
}

// The release recorded for a rollback carries the version of the release it
// returned to and what it returned to. Both rollback paths (the API, and the
// CLI writing the App) leave the same note and annotation, so this is the
// state either leaves; the release of a deploy carries neither rollbackTo.
func TestRollbackReleaseCarriesItsVersionAndWhatItReturnedTo(t *testing.T) {
	imgA := "10.96.0.50:5000/apps/default/rc@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgB := "10.96.0.50:5000/apps/default/rc@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	verA := &shpyrdv1.CatalogVersion{Entry: "fluxyr", Digest: "sha256:a", Commit: "0123456789abcdef0123456789abcdef01234567", Revision: "v1"}
	verB := &shpyrdv1.CatalogVersion{Entry: "fluxyr", Digest: "sha256:b", Commit: "89abcdef0123456789abcdef0123456789abcdef", Revision: "v2"}
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "app-rc", Generation: 3, Annotations: map[string]string{
			shpyrdv1.AnnotationReleaseNote:     "Rollback to v1",
			shpyrdv1.AnnotationRollbackTo:      "1",
			shpyrdv1.AnnotationCatalogEntry:    "fluxyr",
			shpyrdv1.AnnotationCatalogDigest:   "sha256:b",
			shpyrdv1.AnnotationCatalogCommit:   verB.Commit,
			shpyrdv1.AnnotationCatalogRevision: "v2",
		}},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: verB.Commit}},
			Image:  imgA,
		},
		Status: shpyrdv1.AppStatus{Releases: []shpyrdv1.Release{
			{Number: 1, Image: imgA, Source: "012345678901", Catalog: verA},
			{Number: 2, Image: imgB, Source: short(verB.Commit), Catalog: verB},
		}},
	}
	r, _ := newTestReconciler(t, app)
	got := runReconcile(t, r, app)
	rel := got.Status.Releases[len(got.Status.Releases)-1]
	if rel.Number != 3 || rel.RollbackTo != 1 || rel.Catalog == nil || *rel.Catalog != *verA {
		t.Fatalf("the rollback release: %+v", rel)
	}
	for _, earlier := range got.Status.Releases[:2] {
		if earlier.RollbackTo != 0 {
			t.Fatalf("a release recorded for anything else carries no rollbackTo: %+v", earlier)
		}
	}
}

// An image deployed while a rollback request is still pending is no
// rollback: the release recorded for it says nothing of the rollback.
func TestAnImageDeployedWhileARollbackIsPendingRecordsNoRollback(t *testing.T) {
	imgA := "10.96.0.50:5000/apps/default/rp@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgB := "10.96.0.50:5000/apps/default/rp@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	imgC := "10.96.0.50:5000/apps/default/rp@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "rp", Namespace: "app-rp", Generation: 3, Annotations: map[string]string{
			shpyrdv1.AnnotationRollbackTo: "1",
		}},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: "main"}},
			Image:  imgC, // deployed after the rollback to v1 (imgA) was asked for
		},
		Status: shpyrdv1.AppStatus{Releases: []shpyrdv1.Release{
			{Number: 1, Image: imgA, Description: "Initial deploy", Source: "aaaa11112222"},
			{Number: 2, Image: imgB, Description: "Deploy", Source: "bbbb33334444"},
		}},
	}
	r, _ := newTestReconciler(t, app)
	got := runReconcile(t, r, app)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].Image != imgC || got.Status.Releases[2].RollbackTo != 0 {
		t.Fatalf("releases: %+v", got.Status.Releases)
	}
}

// The tests below drive the reconciler from a project's start to the state
// they check, so the mark they read is the one the controller writes.

const (
	holdImgA = "10.96.0.50:5000/apps/default/hold@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	holdImgB = "10.96.0.50:5000/apps/default/hold@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type holdProject struct {
	t *testing.T
	r *AppReconciler
	c client.Client
}

func newHoldProject(t *testing.T, image string) *holdProject {
	t.Helper()
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "hold", Namespace: "app-hold", Generation: 1},
		Spec:       shpyrdv1.AppSpec{Image: image},
	}
	env := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hold-env", Namespace: "app-hold"}, Data: map[string][]byte{"V": []byte("0")}}
	r, c := newTestReconciler(t, app, env)
	p := &holdProject{t: t, r: r, c: c}
	p.reconcile()
	return p
}

func (p *holdProject) reconcile() *shpyrdv1.App {
	p.t.Helper()
	return runReconcile(p.t, p.r, &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "hold", Namespace: "app-hold"}})
}

// config changes the config vars and reconciles: a release of the same image.
func (p *holdProject) config(value string) *shpyrdv1.App {
	p.t.Helper()
	env := &corev1.Secret{}
	if err := p.c.Get(context.Background(), types.NamespacedName{Namespace: "app-hold", Name: "hold-env"}, env); err != nil {
		p.t.Fatal(err)
	}
	env.Data["V"] = []byte(value)
	if err := p.c.Update(context.Background(), env); err != nil {
		p.t.Fatal(err)
	}
	return p.reconcile()
}

// edit writes the App as a client does, then reconciles.
func (p *holdProject) edit(f func(*shpyrdv1.App)) *shpyrdv1.App {
	p.t.Helper()
	cur := &shpyrdv1.App{}
	if err := p.c.Get(context.Background(), types.NamespacedName{Namespace: "app-hold", Name: "hold"}, cur); err != nil {
		p.t.Fatal(err)
	}
	f(cur)
	if err := p.c.Update(context.Background(), cur); err != nil {
		p.t.Fatal(err)
	}
	return p.reconcile()
}

func (p *holdProject) deploy(image, note string) *shpyrdv1.App {
	p.t.Helper()
	return p.edit(func(a *shpyrdv1.App) {
		a.Spec.Image = image
		if note != "" {
			a.Annotations = map[string]string{shpyrdv1.AnnotationReleaseNote: note}
		}
	})
}

// rollback pins the image of release n and asks for it, as the API and the
// CLI both do.
func (p *holdProject) rollback(n int) *shpyrdv1.App {
	p.t.Helper()
	return p.edit(func(a *shpyrdv1.App) {
		a.Spec.Image = a.ReleaseByNumber(n).Image
		a.Annotations = map[string]string{shpyrdv1.AnnotationReleaseNote: fmt.Sprintf("Rollback to v%d", n), shpyrdv1.AnnotationRollbackTo: fmt.Sprint(n)}
	})
}

func wantHold(t *testing.T, got *shpyrdv1.App, want *shpyrdv1.RollbackHold) {
	t.Helper()
	switch h := got.Status.RollbackHold; {
	case want == nil && h != nil:
		t.Fatalf("rollbackHold = %+v, want none", *h)
	case want != nil && (h == nil || *h != *want):
		t.Fatalf("rollbackHold = %+v, want %+v", h, *want)
	}
}

// A rollback leaves the mark when the controller consumes it, and the mark
// outlives the release recorded for the rollback, which 25 more releases
// push out of the history.
func TestRollbackHoldSurvivesTheHistory(t *testing.T) {
	p := newHoldProject(t, holdImgA)
	p.deploy(holdImgB, "")
	got := p.rollback(1)
	wantHold(t, got, &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
	if got.Annotations[shpyrdv1.AnnotationRollbackTo] != "" {
		t.Errorf("the request must be consumed: %v", got.Annotations)
	}
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].RollbackTo != 1 {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	for i := 1; i <= 25; i++ {
		got = p.config(fmt.Sprintf("c%d", i))
	}
	if got.Status.Releases[0].Number == 1 {
		t.Fatalf("the rollback's release is still in the history: %+v", got.Status.Releases[0])
	}
	wantHold(t, got, &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
}

// A rollback that records no release (the config of the release returned to
// is the current one) leaves the mark too.
func TestRollbackThatRecordsNoReleaseLeavesTheHold(t *testing.T) {
	p := newHoldProject(t, holdImgA)
	p.config("y")
	got := p.config("0") // v3: image A, the config of v1
	if n := len(got.Status.Releases); n != 3 {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	got = p.rollback(1)
	if n := len(got.Status.Releases); n != 3 {
		t.Fatalf("the rollback must record no release: %+v", got.Status.Releases)
	}
	if got.Annotations[shpyrdv1.AnnotationRollbackTo] != "" {
		t.Errorf("the request must be consumed: %v", got.Annotations)
	}
	wantHold(t, got, &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
}

// What is not a rollback leaves no mark, and ends one: an image deployed
// again by hand (A, B, A) even with the words of a rollback in its note, an
// image deployed while a rollback was pending, and an image deployed by hand
// after a rollback, then the first image again.
func TestOnlyARollbackLeavesAHold(t *testing.T) {
	t.Run("an image deployed again", func(t *testing.T) {
		p := newHoldProject(t, holdImgA)
		p.deploy(holdImgB, "")
		got := p.deploy(holdImgA, "Rollback to v1")
		wantHold(t, got, nil)
		if n := len(got.Status.Releases); n != 3 {
			t.Fatalf("releases = %+v", got.Status.Releases)
		}
	})
	t.Run("an image deployed while a rollback was pending", func(t *testing.T) {
		p := newHoldProject(t, holdImgA)
		p.deploy(holdImgB, "")
		got := p.edit(func(a *shpyrdv1.App) {
			a.Spec.Image = "10.96.0.50:5000/apps/default/hold@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
			a.Annotations = map[string]string{shpyrdv1.AnnotationRollbackTo: "1"}
		})
		wantHold(t, got, nil)
	})
	t.Run("a rollback, a deploy by hand, the first image by hand", func(t *testing.T) {
		p := newHoldProject(t, holdImgA)
		p.deploy(holdImgB, "")
		wantHold(t, p.rollback(1), &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
		wantHold(t, p.deploy(holdImgB, ""), nil)
		wantHold(t, p.deploy(holdImgA, ""), nil)
	})
}

// A project held by a rollback under the previous controller has the
// rollback's release in its history and no mark. One reconcile gives it the
// mark, which then outlives that release.
func TestRollbackHoldIsGivenToAProjectHeldBeforeIt(t *testing.T) {
	p := newHoldProject(t, holdImgA)
	p.deploy(holdImgB, "")
	got := p.rollback(1)
	for i := 1; i <= 3; i++ {
		got = p.config(fmt.Sprintf("c%d", i))
	}
	// The state the previous controller leaves: the release with rollbackTo
	// and the config releases after it, no mark.
	old := &shpyrdv1.App{}
	if err := p.c.Get(context.Background(), types.NamespacedName{Namespace: "app-hold", Name: "hold"}, old); err != nil {
		t.Fatal(err)
	}
	old.Status.RollbackHold = nil
	old.Status.RollbackHoldSettled = false // the previous controller knew no such field
	if err := p.c.Status().Update(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if n := len(old.Status.Releases); n != 6 || old.Status.Releases[2].RollbackTo != 1 {
		t.Fatalf("releases = %+v", old.Status.Releases)
	}
	got = p.reconcile()
	wantHold(t, got, &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
	for i := 4; i <= 28; i++ {
		got = p.config(fmt.Sprintf("c%d", i))
	}
	if got.Status.Releases[0].Number == 1 {
		t.Fatalf("the rollback's release is still in the history")
	}
	wantHold(t, got, &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
}

// A rollback, a deploy from source that releases the pin before its build
// releases anything, then the rolled-back image deployed by hand, with a
// reconcile after each step: the history still ends with the rollback's
// release, and it must not give the mark back.
func TestRollbackHoldIsNotGivenBackAfterASourceDeploy(t *testing.T) {
	p := newHoldProject(t, holdImgA)
	p.deploy(holdImgB, "")
	wantHold(t, p.rollback(1), &shpyrdv1.RollbackHold{Image: holdImgA, Release: 1})
	got := p.edit(func(a *shpyrdv1.App) { a.Spec.Image = "" })
	wantHold(t, got, nil)
	if n := len(got.Status.Releases); n != 3 || got.Status.Releases[2].RollbackTo != 1 {
		t.Fatalf("releases = %+v", got.Status.Releases)
	}
	got = p.deploy(holdImgA, "")
	wantHold(t, got, nil)
	got = p.reconcile()
	wantHold(t, got, nil)
}

// A project the controller reconciled from the start is never eligible for
// the backfill, and the fact it was evaluated is on its status.
func TestRollbackHoldBackfillRunsOncePerProject(t *testing.T) {
	p := newHoldProject(t, holdImgA)
	if !p.reconcile().Status.RollbackHoldSettled {
		t.Fatal("the first reconcile must record the evaluation")
	}
}
