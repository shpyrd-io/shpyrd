package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/buildpush"
	"github.com/shpyrd-io/shpyrd/pkg/buildtrust"
	"github.com/shpyrd-io/shpyrd/pkg/gitauth"
)

const testDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// testPushImage is the image of the push step in tests. Config.Defaults
// takes it from the server's own image, which the package's tests name
// here.
const testPushImage = "ghcr.io/shpyrd-io/shpyrd-server:test"

func init() { os.Setenv("SHPYRD_SERVER_IMAGE", testPushImage) }

// testRepo is the repository the test app's builds push to.
const testRepo = "10.96.0.50:5000/apps/default/dk"

// containerNamed finds a container of a pod spec, init or main, by name.
func containerNamed(t *testing.T, spec corev1.PodSpec, name string) corev1.Container {
	t.Helper()
	for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %q in the pod", name)
	return corev1.Container{}
}

func dockerfileApp() *shpyrdv1.App {
	return &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "dk", Namespace: "app-dk", Generation: 1},
		Spec: shpyrdv1.AppSpec{
			Source: &shpyrdv1.Source{Blob: &shpyrdv1.BlobSource{
				URL: "http://shpyrd-server.shpyrd-system.svc/api/sources/abc.tgz", SHA256: "abc123abc123abc123", Ref: "0123456789ab",
			}},
			Build: &shpyrdv1.Build{
				Strategy: shpyrdv1.StrategyDockerfile, Dockerfile: "deploy/Dockerfile", Target: "runtime",
				Env: []corev1.EnvVar{{Name: "NODE_ENV", Value: "production"}},
			},
		},
	}
}

func getJob(t *testing.T, c client.Client, ns, name string) *batchv1.Job {
	t.Helper()
	j := &batchv1.Job{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, j); err != nil {
		t.Fatalf("job %s: %v", name, err)
	}
	return j
}

// finishBuild marks the Job finished and creates its pod as the cluster
// leaves it: on success the push step's termination message holds the
// report; on failure the BuildKit step's holds the end of its output.
func finishBuild(t *testing.T, c client.Client, job *batchv1.Job, exitCode int32, message string) {
	t.Helper()
	state := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Message: message}}
	status := corev1.PodStatus{Phase: corev1.PodSucceeded}
	if exitCode == 0 {
		status.ContainerStatuses = []corev1.ContainerStatus{{Name: pushContainer, State: state}}
	} else {
		status.InitContainerStatuses = []corev1.ContainerStatus{{Name: buildContainer, State: state}}
	}
	createBuildPod(t, c, job, status)
	markBuildJobFinished(t, c, job, exitCode)
}

func createBuildPod(t *testing.T, c client.Client, job *batchv1.Job, status corev1.PodStatus) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x1", Namespace: job.Namespace, Labels: job.Spec.Template.Labels},
		Spec:       job.Spec.Template.Spec,
		Status:     status,
	}
	if err := c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
}

func markBuildJobFinished(t *testing.T, c client.Client, job *batchv1.Job, exitCode int32) {
	t.Helper()
	if exitCode == 0 {
		job.Status.Succeeded = 1
	} else {
		job.Status.Failed = 1
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	}
	if err := c.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
}

func TestDockerfileBuildJob(t *testing.T) {
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)

	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseBuilding || got.Status.LatestBuild != "dk-build-1" {
		t.Fatalf("phase = %q build=%q (%s)", got.Status.Phase, got.Status.LatestBuild, got.Status.Message)
	}
	img := &unstructured.Unstructured{}
	img.SetGroupVersionKind(KpackImageGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "app-dk", Name: "dk"}, img); err == nil {
		t.Error("no kpack Image must be created for Dockerfile builds")
	}

	job := getJob(t, c, "app-dk", "dk-build-1")
	if job.Labels[shpyrdv1.LabelBuildNumber] != "1" || job.Annotations[shpyrdv1.AnnotationBuildKey] == "" {
		t.Errorf("job labels/annotations: %v %v", job.Labels, job.Annotations)
	}
	if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].Name != "dk" {
		t.Error("job must be owned by the app")
	}
	spec := job.Spec.Template.Spec
	if job.Spec.Template.Labels[shpyrdv1.LabelBuild] != "dk-build-1" {
		t.Errorf("build pods must carry %s: %v", shpyrdv1.LabelBuild, job.Spec.Template.Labels)
	}
	if len(spec.InitContainers) != 2 || spec.InitContainers[0].Name != fetchContainer || !strings.Contains(spec.InitContainers[0].Command[2], "wget -qO /tmp/source.tgz 'http://shpyrd-server.shpyrd-system.svc:8082/api/sources/abc.tgz'") {
		t.Errorf("fetch script: %+v", spec.InitContainers)
	}
	build := containerNamed(t, spec, buildContainer)
	args := strings.Join(build.Args, " ")
	for _, want := range []string{
		"--local context=/workspace/src",
		"--opt filename=deploy/Dockerfile",
		"--opt target=runtime",
		"--opt build-arg:NODE_ENV=production",
		"--output type=oci,tar=false,dest=/output/image",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("buildctl args miss %q: %s", want, args)
		}
	}
	push := containerNamed(t, spec, pushContainer)
	if got := strings.Join(push.Args, " "); !strings.Contains(got, "--repository "+testRepo+" --tag b1") || !strings.Contains(got, "--insecure") {
		t.Errorf("push step arguments: %s", got)
	}
	if build.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError || push.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
		t.Error("build steps must fall back to logs for the failure reason")
	}
	if sc := build.SecurityContext; sc == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeUnconfined || *sc.RunAsUser != 1000 {
		t.Errorf("rootless buildkit security context: %+v", sc)
	}

	// Same source again: no new build.
	runReconcile(t, r, app)
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace("app-dk")); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("jobs = %d (%v)", len(jobs.Items), err)
	}

	// The build succeeds and reports its digest.
	finishBuild(t, c, job, 0, `{"image":"10.96.0.50:5000/apps/default/dk@`+testDigest+`","revision":""}`)
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseDeploying {
		t.Fatalf("phase = %q (%s), want Deploying", got.Status.Phase, got.Status.Message)
	}
	if got.Status.Image != "10.96.0.50:5000/apps/default/dk@"+testDigest {
		t.Errorf("status.image = %q", got.Status.Image)
	}
	if len(got.Status.Releases) != 1 || got.Status.Releases[0].Description != "Initial deploy 0123456789ab" {
		t.Errorf("releases = %+v", got.Status.Releases)
	}
	if getJob(t, c, "app-dk", "dk-build-1").Annotations[shpyrdv1.AnnotationBuildImage] == "" {
		t.Error("finished job must be annotated with its image")
	}

	// A new archive triggers build 2; its failure keeps the release and
	// says, in words, which step failed (BuildKit's lines stay in the log).
	app = got
	app.Spec.Source.Blob.SHA256, app.Spec.Source.Blob.Ref = "def456def456def456", "fedcba987654"
	if err := c.Update(context.Background(), app); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if got.Status.LatestBuild != "dk-build-2" || got.Status.Phase != shpyrdv1.PhaseBuilding {
		t.Fatalf("build=%q phase=%q", got.Status.LatestBuild, got.Status.Phase)
	}
	markDeploymentReady(t, c, "app-dk", "dk-web", 1)
	finishBuild(t, c, getJob(t, c, "app-dk", "dk-build-2"), 1, "#5 [2/3] RUN npm ci\n#5 ERROR: process \"/bin/sh -c npm ci\" did not complete successfully: exit code: 1\nerror: failed to solve: process did not complete successfully\n")
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, "while running `npm ci` (exit status 1)") || !strings.Contains(got.Status.Message, "previous release keeps running") || strings.Contains(got.Status.Message, "failed to solve") {
		t.Fatalf("phase = %q (%s)", got.Status.Phase, got.Status.Message)
	}
	if got.Status.Image != "10.96.0.50:5000/apps/default/dk@"+testDigest || len(got.Status.Releases) != 1 {
		t.Error("previous release must keep running after a failed build")
	}
}

func TestDockerfileGitFetchAndProcesses(t *testing.T) {
	app := dockerfileApp()
	app.Spec.Source = &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://github.com/o/r.git", Revision: "v1.2"}, SubPath: "services/api"}
	app.Spec.Processes = map[string]shpyrdv1.Process{"web": {}, "worker": {}}
	r, c := newTestReconciler(t, pinGit(app, testCommit))

	got := runReconcile(t, r, app)
	job := getJob(t, c, "app-dk", "dk-build-1")
	fetch := job.Spec.Template.Spec.InitContainers[0].Command[2]
	if !strings.Contains(fetch, "git clone --quiet --depth 1 --branch \"$rev\"") || !strings.Contains(fetch, "rev='"+testCommit+"'") {
		t.Errorf("git fetch script: %s", fetch)
	}
	if args := strings.Join(containerNamed(t, job.Spec.Template.Spec, buildContainer).Args, " "); !strings.Contains(args, "--local context=/workspace/src/services/api") {
		t.Errorf("subPath must select the context dir: %s", args)
	}

	// Finish with a resolved revision; the worker lacks a command so the
	// rollout is refused with a clear message.
	finishBuild(t, c, job, 0, `{"image":"10.96.0.50:5000/apps/default/dk@`+testDigest+`","revision":"9f8e7d6c5b4a3210"}`)
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, `process "worker" needs a command`) {
		t.Fatalf("phase = %q (%s)", got.Status.Phase, got.Status.Message)
	}

	app = got
	app.Spec.Processes["worker"] = shpyrdv1.Process{Command: []string{"node", "worker.js"}}
	if err := c.Update(context.Background(), app); err != nil {
		t.Fatal(err)
	}
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseDeploying {
		t.Fatalf("phase = %q (%s)", got.Status.Phase, got.Status.Message)
	}
	if len(got.Status.Releases) != 1 || got.Status.Releases[0].Source != "9f8e7d6c5b4a" {
		t.Errorf("release source should be the resolved commit: %+v", got.Status.Releases)
	}
}

func TestBuildKeyAndFailureSummary(t *testing.T) {
	a := dockerfileApp()
	b := dockerfileApp()
	if buildKey(a) != buildKey(b) {
		t.Error("same spec must give the same key")
	}
	b.Spec.Build.Target = "debug"
	if buildKey(a) == buildKey(b) {
		t.Error("build settings are part of the key")
	}
	c := dockerfileApp()
	c.Spec.Source.Blob.SHA256 = "other"
	if buildKey(a) == buildKey(c) {
		t.Error("the source is part of the key")
	}

	// A failed BuildKit build is told in words: the RUN step's command,
	// never BuildKit's lines (#52).
	got := describeBuildFailure("dockerfile", "#7 [build 4/5] RUN npm run build\n#7 ERROR: process \"/bin/sh -c npm run build\" did not complete successfully: exit code: 1\n------\nerror: failed to solve: process \"/bin/sh -c npm run build\" did not complete successfully: exit code: 1\n")
	if got != "The build failed while running `npm run build` (exit status 1). "+buildLogHint {
		t.Errorf("summary = %q", got)
	}
	if got := describeBuildFailure("dockerfile", "#3 ERROR: not found\nerror: failed to solve: not found\n"); got != "The Dockerfile build failed. "+buildLogHint {
		t.Errorf("fallback summary = %q", got)
	}
	if shellQuote("it's") != `'it'\''s'` {
		t.Errorf("shellQuote = %s", shellQuote("it's"))
	}
}

// #117: a workspace with limits covers every pod that asks for resources
// with its quota, and Kubernetes then refuses a pod in which any container
// declares no CPU or memory request. The build's containers all declare
// both.
func TestBuildJobDeclaresRequestsInEveryContainer(t *testing.T) {
	r, _ := newTestReconciler(t)
	job, err := r.Config.desiredBuildJob(dockerfileApp(), 1, "k", gitauth.Build{})
	if err != nil {
		t.Fatal(err)
	}
	if fault := QuotaRequestsFault(job.Spec.Template.Spec); fault != "" {
		t.Error(fault)
	}
	pod := OneOffPod(dockerfileApp(), "10.96.0.50:5000/apps/default/dk@"+testDigest, []string{"rake", "db:migrate"}, corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")}}, false, false, "")
	if fault := QuotaRequestsFault(pod.Spec); fault != "" {
		t.Error(fault)
	}
	// The guard itself: one container asking, one not.
	bad := job.Spec.Template.Spec.DeepCopy()
	bad.InitContainers[0].Resources = corev1.ResourceRequirements{}
	if fault := QuotaRequestsFault(*bad); !strings.Contains(fault, fetchContainer) {
		t.Errorf("a container without requests beside one with: fault = %q", fault)
	}
}

// #117: a build whose instance the workspace's quota refuses does not sit
// "building" until its 30-minute deadline. It fails at once, says why in
// words, and the platform stops asking.
func TestBuildRefusedAtCreation(t *testing.T) {
	for _, tc := range []struct {
		name, event, want string
	}{
		{
			"the platform's own fault",
			`Error creating: pods "dk-build-1-kr98m" is forbidden: failed quota: shpyrd: must specify requests.cpu for: fetch; requests.memory for: fetch`,
			"The build cannot start: the platform asked for it without the resource requests the workspace's ceiling needs. This is a platform error, not your app's",
		},
		{
			"the workspace's ceiling",
			`Error creating: pods "dk-build-1-kr98m" is forbidden: exceeded quota: shpyrd, requested: requests.memory=512Mi, used: requests.memory=256Mi, limited: requests.memory=512Mi`,
			"The build cannot start: the workspace's memory ceiling is 512Mi, 256Mi of it taken",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			app := dockerfileApp()
			r, c := newTestReconciler(t, app)
			kube := kubefake.NewSimpleClientset()
			r.Kube = kube
			got := runReconcile(t, r, app)
			job := getJob(t, c, "app-dk", "dk-build-1")
			if _, err := kube.CoreV1().Events("app-dk").Create(ctx, &corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "refused", Namespace: "app-dk"},
				InvolvedObject: corev1.ObjectReference{Kind: "Job", Name: job.Name, Namespace: "app-dk"},
				Reason:         "FailedCreate", Message: tc.event, LastTimestamp: metav1.Now(),
			}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			got = runReconcile(t, r, got)
			if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.HasPrefix(got.Status.Message, tc.want) {
				t.Fatalf("phase=%q message=%q, want Failed: %s", got.Status.Phase, got.Status.Message, tc.want)
			}
			if bad := PlatformWordingFault(got.Status.Message); bad != "" {
				t.Errorf("%q names %q", got.Status.Message, bad)
			}
			job = getJob(t, c, "app-dk", "dk-build-1")
			if job.Spec.Suspend == nil || !*job.Spec.Suspend {
				t.Error("the refused build must stop asking for its instance")
			}
			// It stays failed: the next pass reads the outcome back.
			got = runReconcile(t, r, got)
			if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.HasPrefix(got.Status.Message, tc.want) {
				t.Errorf("next pass: phase=%q message=%q", got.Status.Phase, got.Status.Message)
			}
		})
	}
}

func TestDockerfileSupersededBuilds(t *testing.T) {
	for _, state := range []string{"pending", "active", "failed without pod", "succeeded"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			app := dockerfileApp()
			r, c := newTestReconciler(t, app)
			if _, err := r.reconcileDockerfileBuild(ctx, app, gitauth.Build{}); err != nil {
				t.Fatal(err)
			}
			old := getJob(t, c, app.Namespace, "dk-build-1")
			switch state {
			case "active":
				old.Status.Active = 1
				if err := c.Status().Update(ctx, old); err != nil {
					t.Fatal(err)
				}
			case "failed without pod":
				old.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}
				if err := c.Status().Update(ctx, old); err != nil {
					t.Fatal(err)
				}
			case "succeeded":
				finishBuild(t, c, old, 0, `{"image":"10.96.0.50:5000/apps/default/dk@`+testDigest+`"}`)
			}
			app.Spec.Source.Blob.SHA256 = "new-source"
			for pass := 0; pass < 2; pass++ {
				got, err := r.reconcileDockerfileBuild(ctx, app, gitauth.Build{})
				if err != nil {
					t.Fatal(err)
				}
				if got.LatestBuild != "dk-build-2" || got.Ready != "Unknown" {
					t.Fatalf("replacement state = %+v", got)
				}
				old = getJob(t, c, app.Namespace, "dk-build-1")
				switch state {
				case "pending", "active":
					if !ptr.Deref(old.Spec.Suspend, false) || old.Annotations[shpyrdv1.AnnotationBuildFailure] != "The build was superseded by a newer build." {
						t.Fatalf("superseded build = %+v", old)
					}
				case "failed without pod":
					if ptr.Deref(old.Spec.Suspend, false) || old.Annotations[shpyrdv1.AnnotationBuildFailure] != buildDeadlineMessage {
						t.Fatalf("failed build = %+v", old)
					}
				case "succeeded":
					if ptr.Deref(old.Spec.Suspend, false) || old.Annotations[shpyrdv1.AnnotationBuildImage] != "10.96.0.50:5000/apps/default/dk@"+testDigest || got.LatestImage != "10.96.0.50:5000/apps/default/dk@"+testDigest {
						t.Fatalf("successful history lost: job=%+v state=%+v", old, got)
					}
				}
			}
		})
	}
}

func TestDockerfileOldFailureIsAnnotated(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	for n := 1; n <= 2; n++ {
		job, err := r.Config.desiredBuildJob(app, n, buildKey(app), gitauth.Build{})
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}
		}
		if err := c.Create(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.reconcileDockerfileBuild(ctx, app, gitauth.Build{}); err != nil {
		t.Fatal(err)
	}
	if got := getJob(t, c, app.Namespace, "dk-build-1").Annotations[shpyrdv1.AnnotationBuildFailure]; got != buildDeadlineMessage {
		t.Fatalf("old failure = %q", got)
	}
}

func TestStopBuildDoesNotOverwriteConcurrentCompletion(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	if _, err := r.reconcileDockerfileBuild(ctx, app, gitauth.Build{}); err != nil {
		t.Fatal(err)
	}
	stale := getJob(t, c, app.Namespace, "dk-build-1")
	finishBuild(t, c, stale.DeepCopy(), 0, `{"image":"10.96.0.50:5000/apps/default/dk@`+testDigest+`"}`)
	if err := r.stopBuildJob(ctx, stale, "superseded"); !apierrors.IsConflict(err) {
		t.Fatalf("stale cancellation error = %v, want conflict", err)
	}
	got := getJob(t, c, app.Namespace, stale.Name)
	if ptr.Deref(got.Spec.Suspend, false) || got.Annotations[shpyrdv1.AnnotationBuildFailure] != "" {
		t.Fatalf("completed build was stopped: %+v", got)
	}
}

// githubAppBuild is the App's credential for url, as the controller makes
// it: a token Secret, marked as the App's.
func githubAppBuild(t *testing.T, url, token string) gitauth.Build {
	t.Helper()
	tok := &corev1.Secret{Data: map[string][]byte{gitauth.KeyToken: []byte(token), gitauth.KeyUsername: []byte("x-access-token")}}
	b, err := gitauth.Resolve(url, "dk", "app-dk", nil, tok)
	if err != nil {
		t.Fatal(err)
	}
	b.Kind = gitauth.KindGitHubApp
	return b
}

func TestFetchScriptOfTheGitHubAppWritesNetrc(t *testing.T) {
	app := dockerfileGitApp("https://github.com/acme/dk")
	script := Config{}.fetchScript(app, githubAppBuild(t, app.Spec.Source.Git.URL, "ghs_s3cret"))
	if !strings.Contains(script, ".netrc") || !strings.Contains(script, "machine %s login %s password %s") || !strings.Contains(script, gitAuthDir+"/password") {
		t.Errorf("the App's token is not given to git:\n%s", script)
	}
	if strings.Contains(script, "ghs_s3cret") {
		t.Errorf("the token is inlined:\n%s", script)
	}
}

// TestFetchScriptClonesThroughTheGitHubApp runs the fetch script with git
// against a git host that answers only the App's token.
func TestFetchScriptClonesThroughTheGitHubApp(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	out, err := exec.Command(gitBin, "--exec-path").Output()
	if err != nil {
		t.Skip("no git exec path")
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("no git-http-backend")
	}
	root := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		cmd.Dir, cmd.Env = dir, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	work := filepath.Join(root, "work")
	run(root, "init", "--quiet", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "Dockerfile")
	run(work, "commit", "--quiet", "-m", "first")
	run(root, "clone", "--quiet", "--bare", work, filepath.Join(root, "srv", "acme", "dk.git"))

	git := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + filepath.Join(root, "srv"), "GIT_HTTP_EXPORT_ALL=1"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "x-access-token" || p != "ghs_s3cret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		git.ServeHTTP(w, req)
	}))
	defer srv.Close()

	app := dockerfileGitApp(srv.URL + "/acme/dk.git")
	delete(app.Annotations, shpyrdv1.AnnotationGitCommit) // not pinned: clone the branch
	b := githubAppBuild(t, app.Spec.Source.Git.URL, "ghs_s3cret")
	script := Config{}.fetchScript(app, b)

	// The script's fixed paths, moved under the test's directory.
	tmp, auth, ws, report := filepath.Join(root, "tmp"), filepath.Join(root, "git-auth"), filepath.Join(root, "workspace"), filepath.Join(root, "report")
	for _, d := range []string{tmp, auth, ws, report} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range b.Secret.Data {
		if err := os.WriteFile(filepath.Join(auth, k), v, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script = strings.ReplaceAll(script, "/tmp", tmp)
	script = strings.ReplaceAll(script, gitAuthDir, auth)
	script = strings.ReplaceAll(script, workspaceDir, ws)
	script = strings.ReplaceAll(script, reportDir, report)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(ws, "src", "Dockerfile")); err != nil {
		t.Errorf("not cloned: %v", err)
	}
	if rev, err := os.ReadFile(filepath.Join(report, "revision")); err != nil || len(strings.TrimSpace(string(rev))) != 40 {
		t.Errorf("the revision is recorded for the push step: %q (%v)", rev, err)
	}
}

// A Dockerfile build runs outside the workspace's ceiling (#243), under the
// build priority class the compute quota leaves out, and every container of
// it has a hard memory and CPU ceiling of its own instead.
func TestABuildIsOutsideTheCeilingAndBoundedByItsOwnLimits(t *testing.T) {
	r, _ := newTestReconciler(t)
	job, err := r.Config.desiredBuildJob(dockerfileApp(), 1, "k", gitauth.Build{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.PriorityClassName != BuildPriorityClass {
		t.Errorf("priority class = %q, want %q", pod.PriorityClassName, BuildPriorityClass)
	}
	for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
		mem, cpu := c.Resources.Limits[corev1.ResourceMemory], c.Resources.Limits[corev1.ResourceCPU]
		if mem.IsZero() || cpu.IsZero() {
			t.Errorf("%s has no hard ceiling: %v", c.Name, c.Resources.Limits)
		}
		if req := c.Resources.Requests[corev1.ResourceMemory]; req.Cmp(mem) > 0 {
			t.Errorf("%s asks for more memory (%s) than its limit (%s)", c.Name, req.String(), mem.String())
		}
	}
	build := containerNamed(t, pod, buildContainer)
	if got := build.Resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse(buildMemoryLimit)) != 0 {
		t.Errorf("build memory limit = %s, want %s", got.String(), buildMemoryLimit)
	}
}

// A build past its memory ceiling says so, and names the ceiling.
func TestABuildOutOfMemorySaysSo(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "dk-build-1", Namespace: "app-dk"}}
	for _, tc := range []struct {
		init bool
		want string
	}{
		{false, "The build ran out of memory while building the image: a build may use up to " + buildMemoryLimit},
		{true, "The build ran out of memory while fetching the source: a build may use up to " + buildFetchMemoryLimit},
	} {
		oom := corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", Message: "killed"}}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dk-build-1-oom", Namespace: "app-dk", Labels: map[string]string{shpyrdv1.LabelBuild: job.Name}}}
		if tc.init {
			oom.Name = fetchContainer
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{oom}
		} else {
			oom.Name = buildContainer
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{oom}
		}
		_ = c.Delete(ctx, pod)
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
		if _, msg := r.buildOutcome(ctx, job); !strings.HasPrefix(msg, tc.want) {
			t.Errorf("init=%v: message = %q, want %q", tc.init, msg, tc.want)
		}
	}
}

// A failed Dockerfile build keeps the end of its failed step's output on
// the Job (the runtime's termination message holds the last lines), so the
// log is still there to read once the instance is gone; what it printed of
// the project's secrets is masked, like the log.
func TestAFailedBuildKeepsItsOutput(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: app.BuildEnvName(), Namespace: app.Namespace}, Data: map[string][]byte{"NPM_TOKEN": []byte("s3cr3t-token")}}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "dk-build-1", Namespace: "app-dk", Labels: map[string]string{shpyrdv1.LabelApp: app.Name}},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}}},
	}
	out := "#8 [5/6] RUN npm run build\n#8 1.2 npm error token s3cr3t-token rejected\n#8 ERROR: process \"/bin/sh -c npm run build\" did not complete successfully: exit code: 1\n"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "dk-build-1-x", Namespace: "app-dk", Labels: map[string]string{shpyrdv1.LabelBuild: job.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  buildContainer,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: out}},
		}}},
	}
	r, c := newTestReconciler(t, app, secret, job, pod)
	if err := r.reconcileSupersededBuilds(ctx, app, []batchv1.Job{*job}); err != nil {
		t.Fatal(err)
	}
	got := getJob(t, c, app.Namespace, job.Name).Annotations
	if !strings.Contains(got[shpyrdv1.AnnotationBuildFailure], "while running `npm run build`") {
		t.Errorf("failure = %q", got[shpyrdv1.AnnotationBuildFailure])
	}
	if got[shpyrdv1.AnnotationBuildFailedStep] != "build" {
		t.Errorf("failed step = %q", got[shpyrdv1.AnnotationBuildFailedStep])
	}
	kept := got[shpyrdv1.AnnotationBuildOutput]
	if !strings.Contains(kept, "RUN npm run build") || !strings.Contains(kept, "exit code: 1") {
		t.Errorf("kept output = %q", kept)
	}
	if strings.Contains(kept, "s3cr3t-token") {
		t.Errorf("the kept output shows a secret: %q", kept)
	}
}

// The kept output is the end of the step's output, bounded, without colour
// codes, and never a line cut in the middle.
func TestKeptOutputIsTheEnd(t *testing.T) {
	if got := keptOutput("\x1b[31mred\x1b[0m line\n\n"); got != "red line" {
		t.Errorf("keptOutput = %q", got)
	}
	if keptOutput("   \n") != "" {
		t.Error("blank output kept")
	}
	var b strings.Builder
	for i := 0; b.Len() < 2*keptOutputBytes; i++ {
		fmt.Fprintf(&b, "line %06d of the build's output, long enough to count\n", i)
	}
	b.WriteString("the last line")
	got := keptOutput(b.String())
	if len(got) > keptOutputBytes || !strings.HasSuffix(got, "the last line") || !strings.HasPrefix(got, "line ") {
		t.Errorf("kept %d bytes, starts %q, ends %q", len(got), got[:10], got[len(got)-13:])
	}
}

// The overlay (pkg/catalog): the files a catalog entry adds to an
// upstream repository, laid over the checkout before the build.
func TestTheOverlayIsLaidOverTheSourceAfterTheClone(t *testing.T) {
	app := dockerfileGitApp("https://github.com/acme/dk")
	app.Spec.Source.Overlay = &shpyrdv1.BlobSource{URL: "http://shpyrd-server.shpyrd-system.svc/api/sources/ov.tgz?token=t", SHA256: "deadbeef"}
	script := Config{SystemNamespace: "shpyrd-system"}.fetchScript(app, gitauth.Build{})
	clone := strings.Index(script, "git clone")
	lay := strings.Index(script, "wget -qO /tmp/overlay.tgz")
	if clone < 0 || lay < clone {
		t.Fatalf("the overlay comes after the source:\n%s", script)
	}
	if !strings.Contains(script, "'deadbeef  /tmp/overlay.tgz' | sha256sum -c") || !strings.Contains(script, "tar xzf /tmp/overlay.tgz -C /workspace/src\n") {
		t.Errorf("the overlay is checked and extracted over the source:\n%s", script)
	}
	if !strings.Contains(script, "shpyrd-server.shpyrd-system.svc:"+strconv.Itoa(SourcesPort)) {
		t.Errorf("the overlay is read from the sources port, as a blob is:\n%s", script)
	}
	// With a sub-path the overlay lands in the application's folder.
	app.Spec.Source.SubPath = "apps/agent"
	if script := (Config{}).fetchScript(app, gitauth.Build{}); !strings.Contains(script, "tar xzf /tmp/overlay.tgz -C /workspace/src/apps/agent\n") {
		t.Errorf("the overlay lands in the sub-path:\n%s", script)
	}
	// Without one, nothing is added.
	app.Spec.Source.Overlay = nil
	if script := (Config{}).fetchScript(app, gitauth.Build{}); strings.Contains(script, "overlay") {
		t.Errorf("no overlay, no step:\n%s", script)
	}
}

func TestANewOverlayIsANewBuild(t *testing.T) {
	app := dockerfileGitApp("https://github.com/acme/dk")
	pinGit(app, testCommit)
	before := buildKey(app)
	app.Spec.Source.Overlay = &shpyrdv1.BlobSource{URL: "http://x/ov.tgz", SHA256: "aaa"}
	with := buildKey(app)
	app.Spec.Source.Overlay.SHA256 = "bbb"
	if before == with || with == buildKey(app) {
		t.Fatal("the overlay's digest is part of the build key")
	}
}

func TestABuildpacksBuildWithAnOverlayIsRefusedInWords(t *testing.T) {
	app := dockerfileGitApp("https://github.com/acme/dk")
	app.Spec.Build = nil
	app.Spec.Source.Overlay = &shpyrdv1.BlobSource{URL: "http://x/ov.tgz", SHA256: "aaa"}
	r, _ := newTestReconciler(t, pinGit(app, testCommit))
	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, "go with a Dockerfile build") {
		t.Fatalf("phase %q: %s", got.Status.Phase, got.Status.Message)
	}
}

// registryVolumes names the pod's volumes that hold the registry's Secret.
func registryVolumes(spec corev1.PodSpec, secret string) map[string]bool {
	out := map[string]bool{}
	for _, v := range spec.Volumes {
		if v.Secret != nil && v.Secret.SecretName == secret {
			out[v.Name] = true
		}
	}
	return out
}

// mountedVolumes names the volumes a container mounts.
func mountedVolumes(c corev1.Container) map[string]bool {
	out := map[string]bool{}
	for _, m := range c.VolumeMounts {
		out[m.Name] = true
	}
	return out
}

func buildPodContainers(spec corev1.PodSpec) []corev1.Container {
	return append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
}

// The build step holds nothing of the registry: no Secret, no docker
// config, no registry output, no registry cache. The push step alone
// mounts the Secret, and runs once BuildKit has ended.
func TestBuildKitHoldsNoRegistryCredential(t *testing.T) {
	for _, tc := range []struct {
		name     string
		insecure bool
		bundle   string
	}{
		{"private registry over TLS", false, ""},
		{"private registry with the platform's bundle", false, "shpyrd-ca-bundle"},
		{"registry over plain HTTP", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newTestReconciler(t)
			r.Config.RegistrySecret, r.Config.RegistryInsecure, r.Config.CABundle = "shpyrd-registry", tc.insecure, tc.bundle
			job, err := r.Config.desiredBuildJob(dockerfileApp(), 1, "k", gitauth.Build{})
			if err != nil {
				t.Fatal(err)
			}
			spec := job.Spec.Template.Spec
			secretVolumes := registryVolumes(spec, "shpyrd-registry")
			if len(secretVolumes) != 1 {
				t.Fatalf("the pod holds the registry Secret in %v volumes", secretVolumes)
			}

			// BuildKit: no volume of the Secret, no DOCKER_CONFIG, no registry
			// output or cache.
			build := containerNamed(t, spec, buildContainer)
			for v := range mountedVolumes(build) {
				if secretVolumes[v] {
					t.Errorf("BuildKit mounts the registry Secret (%s)", v)
				}
			}
			for _, e := range build.Env {
				if e.Name == "DOCKER_CONFIG" || e.ValueFrom != nil {
					t.Errorf("BuildKit env %s", e.Name)
				}
			}
			args := strings.Join(append(append([]string{}, build.Command...), build.Args...), " ")
			for _, bad := range []string{"type=image", "push=true", "type=registry", "--import-cache", "--export-cache", "registry.insecure"} {
				if strings.Contains(args, bad) {
					t.Errorf("BuildKit arguments name %q: %s", bad, args)
				}
			}
			if !strings.Contains(args, "--output type=oci,tar=false,dest="+layoutDir) {
				t.Errorf("BuildKit writes no OCI layout: %s", args)
			}

			// Only the push step mounts the Secret.
			var holders []string
			for _, c := range buildPodContainers(spec) {
				for v := range mountedVolumes(c) {
					if secretVolumes[v] {
						holders = append(holders, c.Name)
					}
				}
			}
			if len(holders) != 1 || holders[0] != pushContainer {
				t.Errorf("containers that mount the registry Secret: %v", holders)
			}

			// Ordering: fetch, then BuildKit, both ended before the push
			// step, the pod's only container, starts.
			var inits []string
			for _, c := range spec.InitContainers {
				inits = append(inits, c.Name)
			}
			if strings.Join(inits, ",") != fetchContainer+","+buildContainer {
				t.Errorf("init containers = %v", inits)
			}
			if len(spec.Containers) != 1 || spec.Containers[0].Name != pushContainer {
				t.Errorf("containers = %+v", spec.Containers)
			}
			for _, c := range spec.InitContainers {
				if c.RestartPolicy != nil {
					t.Errorf("init container %s runs beside the push step", c.Name)
				}
			}
		})
	}
}

// The push step and BuildKit share the build's output and nothing else;
// the push step reads neither the source nor BuildKit's state; the git
// credential is the fetch step's alone; the revision the fetch step
// records reaches the push step through a volume BuildKit does not mount.
func TestPushStepSharesOnlyTheOutputWithBuildKit(t *testing.T) {
	r, _ := newTestReconciler(t)
	r.Config.RegistrySecret, r.Config.CABundle = "shpyrd-registry", "shpyrd-ca-bundle"
	app := dockerfileGitApp("https://github.com/acme/dk")
	git := githubAppBuild(t, app.Spec.Source.Git.URL, "ghs_s3cret")
	job, err := r.Config.desiredBuildJob(app, 1, "k", git)
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	fetch, build, push := containerNamed(t, spec, fetchContainer), containerNamed(t, spec, buildContainer), containerNamed(t, spec, pushContainer)

	var shared []string
	for v := range mountedVolumes(push) {
		if mountedVolumes(build)[v] && v != buildtrust.VolumeName {
			shared = append(shared, v)
		}
	}
	if len(shared) != 1 || shared[0] != "build-output" {
		t.Errorf("volumes the push step and BuildKit share: %v", shared)
	}
	for _, m := range push.VolumeMounts {
		if m.Name == "workspace" || m.Name == "buildkit" || m.Name == "git-auth" {
			t.Errorf("the push step mounts %s", m.Name)
		}
		if m.Name == "build-output" && !m.ReadOnly {
			t.Error("the push step writes the build's output")
		}
	}

	var gitHolders []string
	for _, c := range buildPodContainers(spec) {
		if hasGitAuthMount(c) {
			gitHolders = append(gitHolders, c.Name)
		}
	}
	if len(gitHolders) != 1 || gitHolders[0] != fetchContainer {
		t.Errorf("containers that mount the git credential: %v", gitHolders)
	}

	// The revision: written by fetch where BuildKit does not mount, read by
	// the push step from there.
	var revisionVolume string
	for _, m := range fetch.VolumeMounts {
		if m.MountPath == reportDir {
			revisionVolume = m.Name
		}
	}
	if revisionVolume == "" || mountedVolumes(build)[revisionVolume] || !mountedVolumes(push)[revisionVolume] {
		t.Errorf("revision volume %q: fetch=%v build=%v push=%v", revisionVolume, mountedVolumes(fetch), mountedVolumes(build), mountedVolumes(push))
	}
	if !strings.Contains(fetch.Command[2], "> "+reportDir+"/revision") {
		t.Errorf("fetch records the revision in %s:\n%s", reportDir, fetch.Command[2])
	}
	if got := strings.Join(push.Args, " "); !strings.Contains(got, "--revision-file "+reportDir+"/revision") || !strings.Contains(got, "--layout "+layoutDir) {
		t.Errorf("push step arguments: %s", got)
	}
}

// The push step runs the configured image with the push command and no
// shell, locked down like the platform's other Jobs; no container of the
// build holds a service account token; every container declares CPU and
// memory requests and limits.
func TestPushStepIsHardened(t *testing.T) {
	r, _ := newTestReconciler(t)
	r.Config.BuildPushImage = "registry.example/shpyrd-server:v9"
	job, err := r.Config.desiredBuildJob(dockerfileApp(), 3, "k", gitauth.Build{})
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	push := containerNamed(t, spec, pushContainer)
	if push.Image != "registry.example/shpyrd-server:v9" || len(push.Command) != 0 || len(push.Args) == 0 || push.Args[0] != "build-push" {
		t.Errorf("push step runs %q command=%v args=%v", push.Image, push.Command, push.Args)
	}
	for _, a := range push.Args {
		if a == "sh" || a == "-c" {
			t.Errorf("the push step runs a shell: %v", push.Args)
		}
	}
	if got := strings.Join(push.Args, " "); !strings.Contains(got, "--repository "+testRepo+" --tag b3") || !strings.Contains(got, "--termination-log /dev/termination-log") {
		t.Errorf("push step arguments: %s", got)
	}
	sc := push.SecurityContext
	if sc == nil || !ptr.Deref(sc.RunAsNonRoot, false) || ptr.Deref(sc.RunAsUser, 0) == 0 || ptr.Deref(sc.AllowPrivilegeEscalation, true) ||
		sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" || len(sc.Capabilities.Add) != 0 ||
		sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || !ptr.Deref(sc.ReadOnlyRootFilesystem, false) || ptr.Deref(sc.Privileged, false) {
		t.Errorf("push security context: %+v", sc)
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Error("the build pod mounts a service account token")
	}
	for _, c := range buildPodContainers(spec) {
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			req, lim := c.Resources.Requests[name], c.Resources.Limits[name]
			if req.IsZero() || lim.IsZero() {
				t.Errorf("%s declares no %s request and limit: %+v", c.Name, name, c.Resources)
			}
		}
	}
}

// With the trust bundle, BuildKit and the push step both get it; with
// RegistryInsecure the push step is told; with no registry Secret none is
// mounted anywhere and the push step still uploads.
func TestPushStepTrustInsecureAndNoSecret(t *testing.T) {
	trust := func(c corev1.Container) (env, mount bool) {
		for _, e := range c.Env {
			env = env || (e.Name == buildtrust.EnvVar && e.Value == buildtrust.MountPath+"/"+buildtrust.BundleKey)
		}
		for _, m := range c.VolumeMounts {
			mount = mount || (m.Name == buildtrust.VolumeName && m.MountPath == buildtrust.MountPath && m.ReadOnly)
		}
		return
	}
	cases := []struct {
		name               string
		secret, bundle     string
		insecure           bool
		wantTrust, wantCfg bool
	}{
		{"in-cluster registry", "", "shpyrd-ca-bundle", false, true, false},
		{"external registry over plain HTTP", "", "", true, false, false},
		{"external registry over TLS with a credential", "shpyrd-registry", "shpyrd-ca-bundle", false, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newTestReconciler(t)
			r.Config.RegistrySecret, r.Config.CABundle, r.Config.RegistryInsecure = tc.secret, tc.bundle, tc.insecure
			job, err := r.Config.desiredBuildJob(dockerfileApp(), 1, "k", gitauth.Build{})
			if err != nil {
				t.Fatal(err)
			}
			spec := job.Spec.Template.Spec
			for _, name := range []string{buildContainer, pushContainer} {
				env, mount := trust(containerNamed(t, spec, name))
				if env != tc.wantTrust || mount != tc.wantTrust {
					t.Errorf("%s: trust env=%v mount=%v, want %v", name, env, mount, tc.wantTrust)
				}
			}
			args := strings.Join(containerNamed(t, spec, pushContainer).Args, " ")
			if got := strings.Contains(args, "--insecure"); got != tc.insecure {
				t.Errorf("--insecure = %v, want %v: %s", got, tc.insecure, args)
			}
			if got := strings.Contains(args, "--docker-config"); got != tc.wantCfg {
				t.Errorf("--docker-config = %v, want %v: %s", got, tc.wantCfg, args)
			}
			if tc.secret == "" {
				for _, v := range spec.Volumes {
					if v.Secret != nil {
						t.Errorf("a Secret is mounted with no registry credential: %s", v.Name)
					}
				}
			}
		})
	}
}

// The controller accepts a result only when it names the repository the Job
// was created to push to, by a sha256 digest. Anything else fails the build
// in words and deploys nothing.
func TestOnlyTheJobsRepositoryIsAccepted(t *testing.T) {
	good := testRepo + "@" + testDigest
	for _, tc := range []struct {
		name, report string
		ok           bool
	}{
		{"its own repository", `{"image":"` + good + `","revision":"abc"}`, true},
		{"another project's repository", `{"image":"10.96.0.50:5000/apps/default/other@` + testDigest + `","revision":""}`, false},
		{"a repository the name only begins", `{"image":"` + testRepo + `-x@` + testDigest + `","revision":""}`, false},
		{"a deeper repository", `{"image":"` + testRepo + `/x@` + testDigest + `","revision":""}`, false},
		{"another registry", `{"image":"registry.example/apps/default/dk@` + testDigest + `","revision":""}`, false},
		{"a tag", `{"image":"` + testRepo + `:b1","revision":""}`, false},
		{"another digest algorithm", `{"image":"` + testRepo + `@sha512:` + strings.Repeat("b", 128) + `","revision":""}`, false},
		{"a short digest", `{"image":"` + testRepo + `@sha256:abc","revision":""}`, false},
		{"a digest with capitals", `{"image":"` + testRepo + `@sha256:` + strings.Repeat("B", 64) + `","revision":""}`, false},
		{"a digest and more", `{"image":"` + good + `x","revision":""}`, false},
		{"no image", `{"revision":"abc"}`, false},
		{"not JSON", `pushed ` + good, false},
		{"a revision with a control character", `{"image":"` + good + `","revision":"a\nb"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := dockerfileApp()
			r, c := newTestReconciler(t, app)
			runReconcile(t, r, app)
			finishBuild(t, c, getJob(t, c, "app-dk", "dk-build-1"), 0, tc.report)
			got := runReconcile(t, r, app)
			job := getJob(t, c, "app-dk", "dk-build-1")
			if tc.ok {
				if got.Status.Image != good || job.Annotations[shpyrdv1.AnnotationBuildImage] != good {
					t.Fatalf("not accepted: image=%q (%s)", got.Status.Image, got.Status.Message)
				}
				return
			}
			if got.Status.Image != "" || len(got.Status.Releases) != 0 || got.Status.Phase != shpyrdv1.PhaseFailed {
				t.Fatalf("a build deployed: phase=%q image=%q releases=%d (%s)", got.Status.Phase, got.Status.Image, len(got.Status.Releases), got.Status.Message)
			}
			if job.Annotations[shpyrdv1.AnnotationBuildImage] != "" || job.Annotations[shpyrdv1.AnnotationBuildFailure] == "" || job.Annotations[shpyrdv1.AnnotationBuildFailedStep] != pushContainer {
				t.Errorf("job annotations: %v", job.Annotations)
			}
			if bad := PlatformWordingFault(got.Status.Message); bad != "" {
				t.Errorf("%q names %q", got.Status.Message, bad)
			}
		})
	}
}

// A build that is superseded while its result is wrong keeps no image.
func TestASupersededBuildWithAWrongResultKeepsNoImage(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	runReconcile(t, r, app)
	finishBuild(t, c, getJob(t, c, "app-dk", "dk-build-1"), 0, `{"image":"10.96.0.50:5000/apps/other@`+testDigest+`"}`)
	app.Spec.Source.Blob.SHA256 = "new-source"
	if _, err := r.reconcileDockerfileBuild(ctx, app, gitauth.Build{}); err != nil {
		t.Fatal(err)
	}
	got := getJob(t, c, app.Namespace, "dk-build-1")
	if got.Annotations[shpyrdv1.AnnotationBuildImage] != "" || got.Annotations[shpyrdv1.AnnotationBuildFailure] == "" {
		t.Errorf("annotations = %v", got.Annotations)
	}
}

// Without the push step's image no build starts: the build fails in words
// that name the platform's setting, and no Job is made. The image defaults
// to the server's own.
func TestNoBuildStartsWithoutAPushImage(t *testing.T) {
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	r.Config.BuildPushImage = ""
	got := runReconcile(t, r, app)
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace("app-dk")); err != nil || len(jobs.Items) != 0 {
		t.Fatalf("jobs = %d (%v)", len(jobs.Items), err)
	}
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, "SHPYRD_BUILD_PUSH_IMAGE") {
		t.Fatalf("phase=%q message=%q", got.Status.Phase, got.Status.Message)
	}
	if _, err := r.Config.desiredBuildJob(app, 1, "k", gitauth.Build{}); err == nil {
		t.Error("a Job was made with no push image")
	}

	// Defaults: the server's image, or nothing.
	t.Setenv("SHPYRD_SERVER_IMAGE", "")
	if img := (Config{}).Defaults().BuildPushImage; img != "" {
		t.Errorf("push image with nothing named = %q", img)
	}
	t.Setenv("SHPYRD_SERVER_IMAGE", "registry.example/shpyrd-server:v1")
	if img := (Config{}).Defaults().BuildPushImage; img != "registry.example/shpyrd-server:v1" {
		t.Errorf("push image defaults to %q", img)
	}
	if img := (Config{BuildPushImage: "other:v2"}).Defaults().BuildPushImage; img != "other:v2" {
		t.Errorf("a named push image = %q", img)
	}
}

// previousShapeJob is a build Job as the controller made it before the push
// step: one init container (fetch) and one container (BuildKit) that pushed
// and reported, told where to by its environment.
func previousShapeJob(t *testing.T, r *AppReconciler, app *shpyrdv1.App, n int) *batchv1.Job {
	t.Helper()
	job, err := r.Config.desiredBuildJob(app, n, buildKey(app), gitauth.Build{})
	if err != nil {
		t.Fatal(err)
	}
	spec := &job.Spec.Template.Spec
	build := containerNamed(t, *spec, buildContainer)
	build.Env = append(build.Env, corev1.EnvVar{Name: "IMAGE_REPO", Value: testRepo})
	spec.InitContainers = spec.InitContainers[:1]
	spec.Containers = []corev1.Container{build}
	return job
}

// A Job created before the upgrade keeps its shape until it ends, and is
// read as it was: the build container's report on success, its output on
// failure.
func TestAJobOfThePreviousShapeIsReadAsBefore(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	job := previousShapeJob(t, r, app, 1)
	if err := controllerutil.SetControllerReference(app, job, r.Scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	finish := func(job *batchv1.Job, exit int32, message string) {
		createBuildPod(t, c, job, corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: buildContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: message}},
		}}})
		markBuildJobFinished(t, c, job, exit)
	}

	finish(getJob(t, c, "app-dk", "dk-build-1"), 0, `{"image":"`+testRepo+`@`+testDigest+`","revision":"0123456789ab"}`)
	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseDeploying || got.Status.Image != testRepo+"@"+testDigest || got.Status.Releases[0].Description != "Initial deploy 0123456789ab" {
		t.Fatalf("success: phase=%q image=%q (%s)", got.Status.Phase, got.Status.Image, got.Status.Message)
	}

	// A report for another repository is no more accepted in the old shape.
	app = got
	app.Spec.Source.Blob.SHA256 = "def456def456def456"
	if err := c.Update(ctx, app); err != nil {
		t.Fatal(err)
	}
	job = previousShapeJob(t, r, app, 2)
	if err := controllerutil.SetControllerReference(app, job, r.Scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	finish(getJob(t, c, "app-dk", "dk-build-2"), 1, "#5 [2/3] RUN npm ci\n#5 ERROR: process \"/bin/sh -c npm ci\" did not complete successfully: exit code: 1\n")
	got = runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.Contains(got.Status.Message, "while running `npm ci` (exit status 1)") {
		t.Fatalf("failure: phase=%q (%s)", got.Status.Phase, got.Status.Message)
	}
	ann := getJob(t, c, "app-dk", "dk-build-2").Annotations
	if ann[shpyrdv1.AnnotationBuildFailedStep] != "build" || !strings.Contains(ann[shpyrdv1.AnnotationBuildOutput], "RUN npm ci") {
		t.Errorf("failure annotations: %v", ann)
	}
}

// A Job of the previous shape whose build ran out of memory, or whose
// fetch failed, reads as before.
func TestAJobOfThePreviousShapeFailsInTheSameWords(t *testing.T) {
	ctx := context.Background()
	app := dockerfileApp()
	r, c := newTestReconciler(t, app)
	job := previousShapeJob(t, r, app, 1)
	if err := c.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	oom := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", Message: "killed"}}
	createBuildPod(t, c, job, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: buildContainer, State: oom}}})
	if _, msg := r.buildOutcome(ctx, job); !strings.HasPrefix(msg, "The build ran out of memory while building the image") {
		t.Errorf("out of memory: %q", msg)
	}
}

// A failed push step reads as the image could not be saved, a fault of the
// platform, and names its step. BuildKit out of memory still says it ran
// out of memory while building the image, a failed fetch and a failed RUN
// step read as before.
func TestAFailedPushStepIsThePlatformsFault(t *testing.T) {
	ctx := context.Background()
	failed := func(status corev1.PodStatus) (*AppReconciler, client.Client, *batchv1.Job) {
		app := dockerfileApp()
		r, c := newTestReconciler(t, app)
		runReconcile(t, r, app)
		job := getJob(t, c, "app-dk", "dk-build-1")
		createBuildPod(t, c, job, status)
		markBuildJobFinished(t, c, job, 1)
		return r, c, getJob(t, c, "app-dk", "dk-build-1")
	}
	terminated := func(name string, exit int32, reason, message string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Reason: reason, Message: message}}}
	}
	ok := terminated(buildContainer, 0, "Completed", "")
	fetched := terminated(fetchContainer, 0, "Completed", "")

	t.Run("push", func(t *testing.T) {
		out := "build push failed error=\"registry: unexpected status 500\"\n"
		r, c, job := failed(corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{fetched, ok},
			ContainerStatuses:     []corev1.ContainerStatus{terminated(pushContainer, 1, "Error", out)},
		})
		_, msg := r.buildOutcome(ctx, job)
		if !strings.HasPrefix(msg, "The build ran, but its image could not be saved: a fault of the platform, not of the app.") || PlatformWordingFault(msg) != "" {
			t.Errorf("message = %q", msg)
		}
		app := dockerfileApp()
		got := runReconcile(t, r, app)
		ann := getJob(t, c, "app-dk", "dk-build-1").Annotations
		if got.Status.Phase != shpyrdv1.PhaseFailed || ann[shpyrdv1.AnnotationBuildFailedStep] != pushContainer || ann[shpyrdv1.AnnotationBuildOutput] == "" {
			t.Errorf("phase=%q (%s) annotations=%v", got.Status.Phase, got.Status.Message, ann)
		}
	})
	t.Run("push words are the same whatever it printed", func(t *testing.T) {
		r, _, job := failed(corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{terminated(pushContainer, 1, "Error", "Cannot find module 'x'\nsh: 1: foo: not found\nDATABASE_URL is not set\n")}})
		_, msg := r.buildOutcome(ctx, job)
		if !strings.HasPrefix(msg, "The build ran, but its image could not be saved") {
			t.Errorf("message = %q", msg)
		}
	})
	t.Run("BuildKit out of memory", func(t *testing.T) {
		r, _, job := failed(corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{fetched, terminated(buildContainer, 137, "OOMKilled", "killed")}})
		if _, msg := r.buildOutcome(ctx, job); !strings.HasPrefix(msg, "The build ran out of memory while building the image: a build may use up to "+buildMemoryLimit) {
			t.Errorf("message = %q", msg)
		}
	})
	t.Run("a failed RUN step", func(t *testing.T) {
		r, _, job := failed(corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{fetched, terminated(buildContainer, 1, "Error", "#7 ERROR: process \"/bin/sh -c npm run build\" did not complete successfully: exit code: 1\n")}})
		if _, msg := r.buildOutcome(ctx, job); !strings.HasPrefix(msg, "The build failed while running `npm run build` (exit status 1).") {
			t.Errorf("message = %q", msg)
		}
	})
	t.Run("a failed fetch", func(t *testing.T) {
		r, _, job := failed(corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{terminated(fetchContainer, 1, "Error", "wget: server returned error\n")}})
		if _, msg := r.buildOutcome(ctx, job); msg != "The build could not fetch the source. "+buildLogHint {
			t.Errorf("message = %q", msg)
		}
	})
	t.Run("a fetch out of memory", func(t *testing.T) {
		r, _, job := failed(corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{terminated(fetchContainer, 137, "OOMKilled", "")}})
		if _, msg := r.buildOutcome(ctx, job); !strings.HasPrefix(msg, "The build ran out of memory while fetching the source") {
			t.Errorf("message = %q", msg)
		}
	})
}

// A revision label never fails a build: whatever label the push step
// reports, as it encodes it, the controller accepts, and the release carries
// it; a label the push step cannot report is reported as none.
func TestTheBuildsRevisionLabelDoesNotFailTheBuild(t *testing.T) {
	good := testRepo + "@" + testDigest
	for _, label := range []string{"v1.2+hotfix", "fix: thing", "versão açaí 日本", `a"b\c <d>&`, "restored archive", ""} {
		t.Run(label, func(t *testing.T) {
			report, err := json.Marshal(buildpush.Report{Image: good, Revision: label})
			if err != nil {
				t.Fatal(err)
			}
			app := dockerfileApp()
			r, c := newTestReconciler(t, app)
			runReconcile(t, r, app)
			finishBuild(t, c, getJob(t, c, "app-dk", "dk-build-1"), 0, string(report))
			got := runReconcile(t, r, app)
			if got.Status.Image != good || got.Status.Phase != shpyrdv1.PhaseDeploying {
				t.Fatalf("phase=%q image=%q (%s)", got.Status.Phase, got.Status.Image, got.Status.Message)
			}
			if ann := getJob(t, c, "app-dk", "dk-build-1").Annotations[shpyrdv1.AnnotationBuildRevision]; ann != label {
				t.Errorf("recorded revision = %q", ann)
			}
		})
	}
}
