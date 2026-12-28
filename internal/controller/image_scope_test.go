package controller

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
)

const (
	scopeRegistry = "10.96.0.50:5000"
	scopeDigestA  = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	scopeDigestB  = "@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func scopeNamespace(app string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-" + app, Labels: map[string]string{shpyrdv1.LabelManagedBy: "shpyrd"}}}
}

func scopeApp(name, image string) *shpyrdv1.App {
	return &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app-" + name, Generation: 1},
		Spec:       shpyrdv1.AppSpec{Image: image},
	}
}

func namespaceRecord(t *testing.T, c client.Client, app string) string {
	t.Helper()
	ns := &corev1.Namespace{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "app-" + app}, ns); err != nil {
		t.Fatal(err)
	}
	return ns.Annotations[imagescope.AnnotationRepositories]
}

func deployments(t *testing.T, c client.Client, ns string) []appsv1.Deployment {
	t.Helper()
	var list appsv1.DeploymentList
	if err := c.List(context.Background(), &list, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, http.ErrHandlerTimeout
}

// A namespace without the record is given it once, from the App as it is
// then; later changes to the App's labels, id, name and slug leave it, and
// it is never given to a second namespace.
func TestNamespaceRecordIsWrittenOnceAndNeverGivenToAnother(t *testing.T) {
	app := scopeApp("one", "ghcr.io/acme/app:1")
	r, c := newTestReconciler(t, app, scopeNamespace("one"))
	runReconcile(t, r, app)
	want := imagescope.NewRecord("default", "one").Encode()
	if got := namespaceRecord(t, c, "one"); got != want {
		t.Fatalf("record = %q, want %q", got, want)
	}
	edits := map[string]func(*shpyrdv1.App){
		"workspace label": func(a *shpyrdv1.App) {
			a.Labels = map[string]string{shpyrdv1.LabelWorkspace: "acme", shpyrdv1.LabelWorkspaceID: "zzz"}
		},
		"id":   func(a *shpyrdv1.App) { a.Spec.ID = "5e3a9d1c-0000-4000-8000-000000000001" },
		"slug": func(a *shpyrdv1.App) { a.Spec.Slug = "other" },
	}
	for name, edit := range edits {
		cur := &shpyrdv1.App{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), cur); err != nil {
			t.Fatal(err)
		}
		edit(cur)
		if err := c.Update(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
		runReconcile(t, r, app)
		if got := namespaceRecord(t, c, "one"); got != want {
			t.Errorf("after a change of the %s the record is %q, want %q", name, got, want)
		}
	}

	// A second project whose App computes the first's repositories is
	// not given its record, and its builds are refused.
	second := scopeApp("two", "")
	second.Name = "one"
	second.Namespace = "app-two"
	second.Spec.Source = &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: "main"}}
	if err := c.Create(context.Background(), scopeNamespace("two")); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	got := runReconcile(t, r, second)
	if rec := namespaceRecord(t, c, "two"); rec != "" {
		t.Errorf("the record of another namespace was given: %q", rec)
	}
	if got.Status.Phase != shpyrdv1.PhaseFailed {
		t.Errorf("phase = %q, want Failed (%s)", got.Status.Phase, got.Status.Message)
	}
}

// A record of another namespace that cannot be read stops this project from
// being given one, and says nothing against it: what it has stays.
func TestAnotherNamespacesUnreadableRecordTakesNothing(t *testing.T) {
	app, bad := scopeApp("one", "ghcr.io/acme/app:1"), scopeNamespace("two")
	bad.Annotations = map[string]string{imagescope.AnnotationRepositories: "nonsense"}
	r, c := newTestReconciler(t, app, scopeNamespace("one"), bad)
	if _, err := r.imageScope(t.Context(), app); !errors.Is(err, errScopeUnread) || errors.Is(err, imagescope.ErrRecord) || errors.Is(err, errScopeRecorded) {
		t.Errorf("scope: %v", err)
	}
	if got := namespaceRecord(t, c, "one"); got != "" {
		t.Errorf("recorded %q", got)
	}
}

// An App whose image is on the platform registry outside its project's
// repositories runs nothing and reads nothing; with an image of its own it
// is rolled on the next reconcile.
func TestImageOutsideTheProjectsRepositoriesIsRefusedAndNothingIsRead(t *testing.T) {
	counting := &countingTransport{}
	for name, image := range map[string]string{
		"other project":      scopeRegistry + "/apps/default/other" + scopeDigestA,
		"tag":                scopeRegistry + "/apps/default/other:v1",
		"host in capitals":   strings.ToUpper(scopeRegistry) + "/apps/default/other" + scopeDigestA,
		"under other's repo": scopeRegistry + "/apps/default/other/builder" + scopeDigestA,
	} {
		t.Run(name, func(t *testing.T) {
			app := scopeApp("mine", image)
			r, c := newTestReconciler(t, app, scopeNamespace("mine"))
			r.ProcessTypes = nil
			r.RegistryHTTP = &http.Client{Transport: counting}
			before := counting.n.Load()
			got := runReconcile(t, r, app)
			if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, "only images of its own repository") {
				t.Fatalf("phase = %q (%s)", got.Status.Phase, got.Status.Message)
			}
			if strings.Contains(got.Status.Message, "apps/default/other") {
				t.Errorf("the message names the other repository: %s", got.Status.Message)
			}
			if d := deployments(t, c, app.Namespace); len(d) != 0 {
				t.Errorf("deployments created: %d", len(d))
			}
			var jobs batchv1.JobList
			if err := c.List(context.Background(), &jobs, client.InNamespace(app.Namespace)); err != nil || len(jobs.Items) != 0 {
				t.Errorf("jobs = %d (%v)", len(jobs.Items), err)
			}
			if counting.n.Load() != before {
				t.Error("the registry was read for the refused image")
			}

			// The image changed to one of the project's own: rolled.
			cur := &shpyrdv1.App{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), cur); err != nil {
				t.Fatal(err)
			}
			cur.Spec.Image = scopeRegistry + "/apps/default/mine" + scopeDigestA
			if err := c.Update(context.Background(), cur); err != nil {
				t.Fatal(err)
			}
			got = runReconcile(t, r, app)
			if got.Status.Phase == shpyrdv1.PhaseFailed {
				t.Fatalf("own image refused: %s", got.Status.Message)
			}
			if d := deployments(t, c, app.Namespace); len(d) != 1 || d[0].Spec.Template.Spec.Containers[0].Image != cur.Spec.Image {
				t.Errorf("deployments = %+v", d)
			}
		})
	}
}

// A refused image leaves what was running as it was.
func TestRefusedImageLeavesTheRunningRelease(t *testing.T) {
	own := scopeRegistry + "/apps/default/mine" + scopeDigestA
	app := scopeApp("mine", own)
	r, c := newTestReconciler(t, app, scopeNamespace("mine"))
	runReconcile(t, r, app)
	cur := &shpyrdv1.App{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), cur); err != nil {
		t.Fatal(err)
	}
	cur.Spec.Image = scopeRegistry + "/apps/default/other" + scopeDigestB
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || got.Status.Image != own || len(got.Status.Releases) != 1 {
		t.Fatalf("phase %q image %q releases %d", got.Status.Phase, got.Status.Image, len(got.Status.Releases))
	}
	d := deployments(t, c, app.Namespace)
	if len(d) != 1 || d[0].Spec.Template.Spec.Containers[0].Image != own {
		t.Errorf("the running Deployment changed: %+v", d)
	}
}

// Images on another host and the shared repositories are not refused.
func TestOtherHostsAndSharedRepositoriesAreNotRefused(t *testing.T) {
	for _, image := range []string{"ghcr.io/acme/app" + scopeDigestA, scopeRegistry + "/shpyrd/builder" + scopeDigestA} {
		app := scopeApp("mine", image)
		r, _ := newTestReconciler(t, app, scopeNamespace("mine"))
		if got := runReconcile(t, r, app); got.Status.Phase == shpyrdv1.PhaseFailed {
			t.Errorf("%s refused: %s", image, got.Status.Message)
		}
	}
}

// A rollback to a release whose image is outside the project's repository
// is not carried out, and the status says so; the previous release a
// fallback puts back is never such a release.
func TestRollbackToAReleaseOutsideTheProjectIsNotCarriedOut(t *testing.T) {
	foreign := scopeRegistry + "/apps/default/other" + scopeDigestA
	own := scopeRegistry + "/apps/default/mine" + scopeDigestB
	app := scopeApp("mine", own)
	app.Annotations = map[string]string{shpyrdv1.AnnotationRollbackTo: "1", shpyrdv1.AnnotationReleaseNote: "Rollback to v1"}
	app.Status.Releases = []shpyrdv1.Release{{Number: 1, Image: foreign, Description: "Deploy"}, {Number: 2, Image: own, Description: "Deploy"}}
	r, c := newTestReconciler(t, app, scopeNamespace("mine"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: app.ReleaseSnapshotName(1), Namespace: app.Namespace}, Data: map[string][]byte{"RESTORED": []byte("1")}})
	got := runReconcile(t, r, app)
	if !strings.Contains(got.Status.Message, "rollback to v1 was not carried out") {
		t.Errorf("message = %q", got.Status.Message)
	}
	env := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: app.Namespace, Name: app.EnvSecretName()}, env); err == nil && string(env.Data["RESTORED"]) != "" {
		t.Error("the config of the refused release was restored")
	}
	for _, rel := range got.Status.Releases {
		if rel.RollbackTo != 0 {
			t.Errorf("a rollback was recorded: %+v", rel)
		}
	}

	so := scopeOutcome{scope: imagescope.Scope{Registry: scopeRegistry, Record: imagescope.NewRecord("default", "mine")}}
	if prev := previousRelease(app, so, "web", own, ""); prev != nil {
		t.Errorf("the fallback uses release v%d", prev.Number)
	}
	app.Status.Releases[0].Image = scopeRegistry + "/apps/default/mine" + scopeDigestA
	if prev := previousRelease(app, so, "web", own, ""); prev == nil || prev.Number != 1 {
		t.Errorf("an own previous release is not used: %+v", prev)
	}
}

// Stale images of other projects are never deleted from the registry.
func TestStaleImagesOutsideTheProjectAreNotPruned(t *testing.T) {
	so := scopeOutcome{scope: imagescope.Scope{Registry: scopeRegistry, Record: imagescope.NewRecord("default", "mine")}}
	app := scopeApp("mine", "")
	mine := scopeRegistry + "/apps/default/mine" + scopeDigestA
	other := "ghcr.io/acme/app" + scopeDigestA
	app.Status.StaleImages = []string{mine, scopeRegistry + "/apps/default/other" + scopeDigestA, other}
	(&AppReconciler{Config: Config{RegistryHost: scopeRegistry}}).dropForeignStale(app, so)
	if len(app.Status.StaleImages) != 2 || app.Status.StaleImages[0] != mine || app.Status.StaleImages[1] != other {
		t.Errorf("stale = %v", app.Status.StaleImages)
	}
}

// An App is built only into the repository recorded for its namespace.
func TestBuildIsRefusedWhenTheComputedRepositoryDiffersFromTheRecord(t *testing.T) {
	app := scopeApp("mine", "")
	app.Spec.Source = &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r", Revision: "main"}}
	app.Labels = map[string]string{shpyrdv1.LabelWorkspace: "default"}
	r, c := newTestReconciler(t, pinGit(app, testCommit), scopeNamespace("mine"))
	got := runReconcile(t, r, app)
	if got.Status.Phase == shpyrdv1.PhaseFailed {
		t.Fatalf("refused before any change: %s", got.Status.Message)
	}
	img := &unstructured.Unstructured{}
	img.SetGroupVersionKind(KpackImageGVK)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), img); err != nil {
		t.Fatalf("kpack image: %v", err)
	}
	if tag, _, _ := unstructured.NestedString(img.Object, "spec", "tag"); tag != scopeRegistry+"/apps/default/mine" {
		t.Fatalf("tag = %q", tag)
	}

	// The labels change after the record exists: nothing is built.
	cur := &shpyrdv1.App{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), cur); err != nil {
		t.Fatal(err)
	}
	cur.Labels = map[string]string{shpyrdv1.LabelWorkspace: "acme"}
	cur.Spec.Image = ""
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, "not built") {
		t.Fatalf("phase %q (%s)", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(app), img); err == nil {
		t.Error("a kpack Image was made for a repository other than the recorded one")
	}
}
