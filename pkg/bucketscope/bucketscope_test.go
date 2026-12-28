package bucketscope

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/objectstore"
)

// namespace is a project's: recorded in one workspace and labelled as of
// one, with that workspace's id; "" leaves each out.
func namespace(name, recorded, slug, id string) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}, Annotations: map[string]string{}}}
	if recorded != "" {
		ns.Annotations[imagescope.AnnotationRepositories] = imagescope.NewRecord(recorded, name).Encode()
	}
	if slug != "" {
		ns.Labels[shpyrdv1.LabelWorkspace] = slug
	}
	if id != "" {
		ns.Labels[shpyrdv1.LabelWorkspaceID] = id
	}
	return ns
}

func TestWhoseBucketAnotherMayServe(t *testing.T) {
	leave := metav1.Now()
	for what, tc := range map[string]struct {
		from, to *corev1.Namespace
		bucket   func(*shpyrdv1.ObjectBucket)
		absent   bool
		want     string // "served", "alias" or "refused"
	}{
		"the same workspace":       {want: "served"},
		"one side without an id":   {to: namespace("to", "k1", "acme", ""), want: "served"},
		"by the default workspace": {from: namespace("from", "k1", "", ""), to: namespace("to", "k1", "main", ""), want: "served"},
		"another record":           {to: namespace("to", "k2", "acme", "w1"), want: "refused"},
		"no record":                {from: namespace("from", "", "acme", "w1"), to: namespace("to", "", "acme", "w1"), want: "refused"},
		"another slug":             {to: namespace("to", "k1", "other", "w1"), want: "refused"},
		"another id":               {to: namespace("to", "k1", "acme", "w2"), want: "refused"},
		"no such bucket":           {absent: true, want: "refused"},
		"on its way out":           {bucket: func(b *shpyrdv1.ObjectBucket) { b.DeletionTimestamp, b.Finalizers = &leave, []string{"x/y"} }, want: "refused"},
		"the platform's":           {bucket: func(b *shpyrdv1.ObjectBucket) { b.Labels = nil }, want: "refused"},
		"a database's backups": {bucket: func(b *shpyrdv1.ObjectBucket) {
			b.OwnerReferences = []metav1.OwnerReference{{APIVersion: shpyrdv1.GroupVersion.String(), Kind: "Postgres", Name: "db"}}
		}, want: "refused"},
		"of a Postgres of others": {bucket: func(b *shpyrdv1.ObjectBucket) {
			b.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Postgres", Name: "db"}}
		}, want: "served"},
		"one that serves another": {bucket: func(b *shpyrdv1.ObjectBucket) { b.Spec.Alias = "shpyrd-x" }, want: "alias"},
	} {
		scheme := runtime.NewScheme()
		if err := errors.Join(corev1.AddToScheme(scheme), shpyrdv1.AddToScheme(scheme)); err != nil {
			t.Fatal(err)
		}
		if tc.from == nil {
			tc.from = namespace("from", "k1", "acme", "w1")
		}
		if tc.to == nil {
			tc.to = namespace("to", "k1", "acme", "w1")
		}
		b := &shpyrdv1.ObjectBucket{ObjectMeta: metav1.ObjectMeta{Name: "uploads", Namespace: "from", Labels: map[string]string{shpyrdv1.LabelProject: "shop"}}}
		if tc.bucket != nil {
			tc.bucket(b)
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.from, tc.to, b).Build()
		name := "uploads"
		if tc.absent {
			name = "nothing"
		}
		source, err := Source(t.Context(), c, "to", objectstore.LogicalBucketName("from", name), "main")
		got := "served"
		var alias *Serves
		if errors.As(err, &alias) {
			got = "alias"
			if alias.Bucket.Name != "uploads" {
				t.Errorf("%s: names %s", what, alias.Bucket.Name)
			}
		} else if _, ok := IsRefused(err); ok {
			got = "refused"
		} else if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got != tc.want || (got == "served") != (source != nil) {
			t.Errorf("%s: %s (%v), want %s", what, got, err, tc.want)
		}
		// To who does not follow it, an alias is a refusal.
		if _, ok := IsRefused(err); ok != (tc.want != "served") {
			t.Errorf("%s: refused %v", what, ok)
		}
	}
}
