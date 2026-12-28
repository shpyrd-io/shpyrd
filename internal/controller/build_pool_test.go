package controller

import (
	"maps"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/gitauth"
)

// Dockerfile builds run on the build pool where there is one, buildpack
// builds never do; and a running build keeps its node (shpyrd-spec-013).
func TestWhereABuildRuns(t *testing.T) {
	for what, tc := range map[string]struct {
		apps, build           string
		dockerfile, buildpack map[string]string
	}{
		"no pools":     {"", "", nil, nil},
		"apps alone":   {"apps", "", map[string]string{PoolLabel: "apps"}, map[string]string{PoolLabel: "apps"}},
		"a build pool": {"apps", "builds", map[string]string{PoolLabel: "builds"}, map[string]string{PoolLabel: "apps"}},
	} {
		r, _ := newTestReconciler(t)
		r.Config.BuildPushImage, r.Config.AppsPool, r.Config.BuildPool = testPushImage, tc.apps, tc.build
		job, err := r.Config.desiredBuildJob(dockerfileApp(), 1, "k", gitauth.Build{})
		if err != nil {
			t.Fatal(err)
		}
		if got := job.Spec.Template.Spec.NodeSelector; !maps.Equal(got, tc.dockerfile) {
			t.Errorf("%s: a Dockerfile build selects %v, want %v", what, got, tc.dockerfile)
		}
		// The build pool's nodes take what tolerates them, and nothing else
		// is let onto them.
		taint := &corev1.Taint{Key: PoolLabel, Value: "builds", Effect: corev1.TaintEffectNoSchedule}
		admitted := false
		for _, tol := range job.Spec.Template.Spec.Tolerations {
			admitted = admitted || tol.ToleratesTaint(klog.Background(), taint, false)
		}
		if n := len(job.Spec.Template.Spec.Tolerations); admitted != (tc.build != "") || n > 1 || n == 1 && !admitted {
			t.Errorf("%s: a Dockerfile build tolerates %v", what, job.Spec.Template.Spec.Tolerations)
		}
		if got := job.Spec.Template.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"]; got != "false" {
			t.Errorf("%s: the autoscaler may take the build's node (%q)", what, got)
		}
		app := sampleApp("bp")
		app.Spec.Source = &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://example.test/r.git"}}
		img, err := r.Config.desiredKpackImage(app, gitauth.Build{})
		if err != nil {
			t.Fatal(err)
		}
		if got, _, _ := unstructured.NestedStringMap(img.Object, "spec", "build", "nodeSelector"); !maps.Equal(got, tc.buildpack) {
			t.Errorf("%s: a buildpack build selects %v, want %v", what, got, tc.buildpack)
		}
		if got, found, _ := unstructured.NestedSlice(img.Object, "spec", "build", "tolerations"); found {
			t.Errorf("%s: a buildpack build tolerates %v", what, got)
		}
	}
}
