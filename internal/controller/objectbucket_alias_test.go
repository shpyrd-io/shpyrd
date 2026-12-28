package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/kube"
	"github.com/shpyrd-io/shpyrd/pkg/objectstore"
	"github.com/shpyrd-io/shpyrd/pkg/project"
)

// An alias reaches the store only when it names a bucket of a project of
// the same workspace; a served bucket stays ready when the first one goes.
func TestAnAliasIsJudgedBeforeTheStoreHearsOfIt(t *testing.T) {
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bucket := func(namespace, name, alias string) *shpyrdv1.ObjectBucket {
		return &shpyrdv1.ObjectBucket{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{shpyrdv1.LabelProject: "p"}}, Spec: shpyrdv1.ObjectBucketSpec{Alias: alias}}
	}
	ns := func(name, ws string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: project.NamespaceLabels(ws, name), Annotations: map[string]string{imagescope.AnnotationRepositories: imagescope.NewRecord(ws, "p").Encode()}}}
	}
	backups := bucket("app-shop", "db-backups", "")
	backups.Labels = map[string]string{shpyrdv1.LabelBucketPostgres: "db"}
	// Labelled as of this workspace now, recorded in another.
	relabelled := ns("app-relabelled", "other")
	relabelled.Labels[shpyrdv1.LabelWorkspace] = "acme"
	// Ready under the name of a store without the gateway.
	stale := bucket("app-copy", "stale", objectstore.LogicalBucketName("app-other", "uploads"))
	stale.Status.Bucket = stale.BucketName()
	good := objectstore.LogicalBucketName("app-shop", "uploads")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "admin", Namespace: "shpyrd-system"}, Data: map[string][]byte{"adminToken": []byte("tok")}},
		ns("app-shop", "acme"), ns("app-copy", "acme"), ns("app-other", "other"),
		bucket("app-shop", "uploads", ""), backups, bucket("app-other", "uploads", ""),
		bucket("app-copy", "good", good), bucket("app-shop", "serves", good),
		bucket("app-copy", "second-hand", objectstore.LogicalBucketName("app-shop", "serves")),
		bucket("app-copy", "foreign", objectstore.LogicalBucketName("app-other", "uploads")),
		bucket("app-copy", "backups", objectstore.LogicalBucketName("app-shop", "db-backups")),
		bucket("app-copy", "relabelled", objectstore.LogicalBucketName("app-relabelled", "uploads")), relabelled, bucket("app-relabelled", "uploads", ""), stale,
		bucket("app-copy", "nothing", objectstore.LogicalBucketName("app-shop", "nothing")),
	).WithStatusSubresource(&shpyrdv1.ObjectBucket{}).Build()
	store := newFakeStore()
	r := &ObjectBucketReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(50), SystemNamespace: "shpyrd-system", AdminSecret: "admin", UseGateway: true,
		Connect: func(string, string, string) (BucketStore, error) { return store, nil }}
	run := func(name string) *shpyrdv1.ObjectBucket {
		t.Helper()
		key := types.NamespacedName{Namespace: "app-copy", Name: name}
		for i := 0; i < 3; i++ {
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("reconcile %s: %v", name, err)
			}
		}
		out := &shpyrdv1.ObjectBucket{}
		if err := c.Get(ctx, key, out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, name := range []string{"foreign", "backups", "nothing", "relabelled", "stale", "second-hand"} {
		b := run(name)
		if b.Status.Phase != shpyrdv1.BucketFailed || b.Status.Bucket == objectstore.LogicalBucketName(b.Namespace, b.Name) || !strings.Contains(b.Status.Message, "contact the platform operator") {
			t.Errorf("%s: status = %+v", name, b.Status)
		}
		if len(store.buckets) != 0 || len(store.users) != 0 {
			t.Errorf("%s: the store was asked for %v, %v", name, store.buckets, store.users)
		}
	}
	if b := run("good"); b.Status.Phase != shpyrdv1.BucketReady || store.buckets[b.Status.Bucket].Alias != good {
		t.Fatalf("a bucket of the same workspace: %+v, store %v", b.Status, store.buckets)
	}
	if err := c.Delete(ctx, bucket("app-shop", "uploads", "")); err != nil {
		t.Fatal(err)
	}
	if b := run("good"); b.Status.Phase != shpyrdv1.BucketReady {
		t.Errorf("after the first bucket is gone: %+v", b.Status)
	}
}
