package controller

import (
	"context"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
)

// What a failed build says (#52), from the end of real build logs (kind,
// kpack 0.18, Paketo): which script failed and why, in words.
func TestDescribeBuildFailure(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, c := range []struct{ step, out, want string }{
		{"build", read("build-missing-variable.log"), "The build failed while running `npm run build`: the app reads the variable DATABASE_URL while building, and it is not set."},
		{"detect", read("build-nothing-detected.log"), "No buildpack recognised the source"},
		{"build", "Paketo Buildpack for Node Run Script 2.3.54\n    Running 'npm run build'\n      Error: Failed to collect page data for /\n      Error: DATABASE_URL não está definida\nexit status 1\n", "the app reads the variable DATABASE_URL while building"},
		{"build", "Paketo Buildpack for Node Run Script 2.3.54\n    Running 'npm run build'\n      Error: Cannot find module 'tailwindcss'\nexit status 1\n", "while running `npm run build`: the module tailwindcss cannot be found."},
		{"build", "Paketo Buildpack for Node Run Script 2.3.54\n    Running 'npm run build'\n      Type error: x is not assignable\nexit status 1\n", "The build failed while running `npm run build` (exit status 1)."},
		{"build", "Paketo Buildpack for Go Build 4.1.0\n  Executing build process\n    something went wrong\n", "The build failed in the Go Build buildpack."},
		{"prepare", "", "The build could not fetch the source."},
		{"export", "", "its image could not be saved"},
		{"push", "", "The build ran, but its image could not be saved: a fault of the platform, not of the app."},
		{"push", "build push failed error=\"registry: unexpected status 500\"\nCannot find module 'x'\n", "The build ran, but its image could not be saved: a fault of the platform, not of the app."},
		{"", "", "The build failed. The build's log has the full output."},
	} {
		got := describeBuildFailure(c.step, c.out)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.step, got, c.want)
		}
		if bad := PlatformWordingFault(got); bad != "" {
			t.Errorf("%s: %q names %q", c.step, got, bad)
		}
	}
}

// A failed kpack build: the app says what failed, read once from the
// failed step's output and kept on the Build; kpack's sentence (a pod, a
// namespace, kubectl) is never shown.
func TestKpackBuildFailureInWords(t *testing.T) {
	ctx := context.Background()
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "app-src", Generation: 1},
		Spec:       shpyrdv1.AppSpec{Source: &shpyrdv1.Source{Git: &shpyrdv1.GitSource{URL: "https://github.com/example/repo"}}},
	}
	kpackSentence := "Error:  Container build terminated with error ERROR: failed to build: exit status 1: For more info use `kubectl logs -n app-src src-build-1-build-pod -c build`"
	build := &unstructured.Unstructured{}
	build.SetGroupVersionKind(KpackBuildGVK)
	build.SetNamespace("app-src")
	build.SetName("src-build-1")
	_ = unstructured.SetNestedSlice(build.Object, []interface{}{map[string]interface{}{"type": "Succeeded", "status": "False", "message": kpackSentence}}, "status", "conditions")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "src-build-1-build-pod", Namespace: "app-src"},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "detect", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			{Name: "build", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 51}}},
		}},
	}
	r, c := newTestReconciler(t, pinGit(app, testCommit), build, pod)
	r.Kube = kubefake.NewSimpleClientset() // its logs answer "fake logs"
	runReconcile(t, r, app)
	img := &unstructured.Unstructured{}
	img.SetGroupVersionKind(KpackImageGVK)
	if err := c.Get(ctx, types.NamespacedName{Namespace: "app-src", Name: "src"}, img); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(img.Object, "src-build-1", "status", "latestBuildRef")
	_ = unstructured.SetNestedField(img.Object, img.GetGeneration(), "status", "observedGeneration")
	_ = unstructured.SetNestedSlice(img.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "False", "message": "Error: Build 'src-build-1' in namespace 'app-src' failed: " + kpackSentence}}, "status", "conditions")
	if err := c.Update(ctx, img); err != nil {
		t.Fatal(err)
	}
	got := runReconcile(t, r, app)
	if got.Status.Phase != shpyrdv1.PhaseFailed || !strings.HasPrefix(got.Status.Message, "The build failed") {
		t.Fatalf("status = %s %q", got.Status.Phase, got.Status.Message)
	}
	for _, s := range []string{got.Status.Message, conditionMessage(got, shpyrdv1.ConditionBuilt), conditionMessage(got, shpyrdv1.ConditionReady)} {
		if bad := PlatformWordingFault(s); bad != "" {
			t.Errorf("%q names %q", s, bad)
		}
	}
	_ = c.Get(ctx, types.NamespacedName{Namespace: "app-src", Name: "src-build-1"}, build)
	if build.GetAnnotations()[shpyrdv1.AnnotationBuildFailure] != got.Status.Message {
		t.Errorf("annotation = %q", build.GetAnnotations()[shpyrdv1.AnnotationBuildFailure])
	}
	if KpackFailure(build) != got.Status.Message {
		t.Errorf("KpackFailure = %q", KpackFailure(build))
	}
}

func conditionMessage(app *shpyrdv1.App, typ string) string {
	for _, c := range app.Status.Conditions {
		if c.Type == typ {
			return c.Message
		}
	}
	return ""
}

// A step the container runtime could not start (seen on kind: "runc
// create failed ... unable to freeze") left no output: the build says the
// platform failed, not that its log has the answer.
func TestBuildStepThatNeverStarted(t *testing.T) {
	ctx := context.Background()
	kpackSentence := "Error:  failed to create containerd task: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: error setting cgroup config for procHooks process: unable to freeze : For more info use `kubectl logs -n app-src src-build-1-build-pod -c build`"
	b := &unstructured.Unstructured{}
	b.SetGroupVersionKind(KpackBuildGVK)
	b.SetNamespace("app-src")
	b.SetName("src-build-1")
	_ = unstructured.SetNestedSlice(b.Object, []interface{}{map[string]interface{}{"type": "Succeeded", "status": "False", "message": kpackSentence}}, "status", "conditions")
	if got := KpackFailure(b); got != notStartedMessage {
		t.Errorf("without the controller's reading: %q", got)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "src-build-1-build-pod", Namespace: "app-src"},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "build", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 128, Reason: "StartError"}}},
		}},
	}
	r, _ := newTestReconciler(t, b, pod)
	r.Kube = kubefake.NewSimpleClientset()
	if got := r.kpackBuildFailure(ctx, b); got != notStartedMessage || PlatformWordingFault(got) != "" {
		t.Errorf("read by the controller: %q", got)
	}
}

func TestRefusedCloneNamesTheFix(t *testing.T) {
	for _, out := range []string{
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled",
		"remote: Repository not found.\nfatal: repository 'https://github.com/acme/api.git/' not found",
		"git@github.com: Permission denied (publickey).\nfatal: Could not read from remote repository.",
		"Error: failed to fetch: authentication required",
		// kpack, an ssh URL with no credential for it (seen on a kind run)
		`unable to fetch references for repository: error creating SSH agent: "SSH agent requested but SSH_AUTH_SOCK not-specified"`,
		// kpack (go-git), a key the host does not accept
		"unable to fetch references for repository: ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey], no supported methods remain",
	} {
		msg := describeBuildFailure("prepare", out)
		if !strings.Contains(msg, "private") || !strings.Contains(msg, "shpyrd git-auth deploy-key") || !strings.Contains(msg, "shpyrd git-auth set") || !strings.Contains(msg, "shpyrd redeploy") {
			t.Errorf("%q -> %s", out, msg)
		}
	}
	// git's real output on a refused host key; only the fetch's marker (a
	// deploy key was used) makes it the host-key message.
	gitOut := "Host key verification failed.\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists."
	if msg := describeBuildFailure("prepare", gitOut+"\n"+hostKeyChangedMarker); !strings.Contains(msg, "host key is not the one recorded") || strings.Contains(msg, "private") {
		t.Errorf("host key with the marker -> %s", msg)
	}
	if msg := describeBuildFailure("prepare", gitOut); !strings.Contains(msg, "private") || !strings.Contains(msg, "shpyrd git-auth deploy-key") || strings.Contains(msg, "host key is not") {
		t.Errorf("no deploy key (no marker) -> %s", msg)
	}
	if msg := describeBuildFailure("prepare", "fatal: unable to access: Could not resolve host"); strings.Contains(msg, "git-auth") {
		t.Errorf("a network failure is not an access failure: %s", msg)
	}
}

// Only a clone of the app's own repository, in the prepare step, gets the
// git-auth hint. An app's own fetch inside the build (npm, go, pip) does not.
func TestAppDependencyFetchIsNotAClone(t *testing.T) {
	for _, c := range []struct{ step, out string }{
		{"build", "npm ERR! code E401\nnpm ERR! Authentication failed for registry"},
		{"dockerfile", "process \"/bin/sh -c go mod download\" did not complete successfully: exit code: 1\nfatal: could not read Username for 'https://github.com': terminal prompts disabled"},
		{"build", "Host key verification failed."},
	} {
		msg := describeBuildFailure(c.step, c.out)
		if strings.Contains(msg, "git-auth") || strings.Contains(msg, "private") {
			t.Errorf("%s: %q -> %s", c.step, c.out, msg)
		}
	}
}

// kpack's prepare step checks it may write the image before it fetches the
// source. A registry refusing the write (read-only during its garbage
// collection, 25 Oct 2026) is the platform's fault, not a source that could
// not be fetched.
func TestRegistryRefusingTheWriteIsThePlatforms(t *testing.T) {
	out := `Loading registry credentials from service account secrets
Loading secret for "10.96.0.50:5000" from secret "shpyrd-registry" at location "/var/build-secrets/shpyrd-registry"
Loading cluster credential helpers
Error verifying write access to "10.96.0.50:5000/apps/ws/app": POST https://10.96.0.50:5000/v2/apps/ws/app/blobs/uploads/: unexpected status code 405 Method Not Allowed: Method not allowed`
	msg := describeBuildFailure("prepare", out)
	if !strings.Contains(msg, "platform's registry") || !strings.Contains(msg, "not of the app") || strings.Contains(msg, "fetch the source") || strings.Contains(msg, "10.96.0.50") {
		t.Errorf("message = %q", msg)
	}
}

// A version of the language the buildpacks do not have yet (#185) says so,
// what they have, and where the app asks for it.
func TestAnUnsupportedLanguageVersionSaysWhatTheBuildpacksHave(t *testing.T) {
	out := "Paketo Buildpack for Go Distribution 2.10.31\n" +
		"  Resolving Go version\n" +
		"    Candidate version sources (in priority order):\n" +
		"      go.mod -> \">= 1.27\"\n\n" +
		`failed to satisfy "go" dependency version constraint ">= 1.27": no compatible versions on "io.buildpacks.stacks.jammy" stack. Supported versions are: [1.25.13, 1.25.14, 1.26.7, 1.26.8]` + "\n" +
		"ERROR: failed to build: exit status 1"
	msg := describeBuildFailure("build", out)
	for _, want := range []string{"Go >= 1.27", "1.25.13, 1.25.14, 1.26.7, 1.26.8", "the go line of go.mod", "Dockerfile", buildLogHint} {
		if !strings.Contains(msg, want) {
			t.Errorf("lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "jammy") || strings.Contains(msg, "Go Distribution") {
		t.Errorf("quotes the output: %s", msg)
	}
	node := `failed to satisfy "node" dependency version constraint "~26": no compatible versions on "io.buildpacks.stacks.jammy" stack. Supported versions are: [22.21.1, 24.11.1]`
	if msg := describeBuildFailure("build", node); !strings.Contains(msg, "Node.js ~26") || !strings.Contains(msg, "package.json") {
		t.Errorf("node: %s", msg)
	}
	other := `failed to satisfy "bundler" dependency version constraint "3.9.x": no compatible versions on "io.buildpacks.stacks.jammy" stack`
	if msg := describeBuildFailure("build", other); !strings.Contains(msg, "bundler 3.9.x") || strings.Contains(msg, "They have") {
		t.Errorf("unnamed dependency, no list: %s", msg)
	}
}
