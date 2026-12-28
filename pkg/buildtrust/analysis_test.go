package buildtrust

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// kpackVersion is the version whose build pod is in testdata: the output of
// its Build.BuildPod for a build with a previous image and a registry cache.
const kpackVersion = "0.18.0"

func kpackPod(t *testing.T) *corev1.Pod {
	t.Helper()
	raw, err := os.ReadFile("testdata/kpack-" + kpackVersion + "-build-pod.json")
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{}
	if err := json.Unmarshal(raw, pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func step(t *testing.T, pod *corev1.Pod, name string) *corev1.Container {
	t.Helper()
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == name {
			return &pod.Spec.InitContainers[i]
		}
	}
	t.Fatalf("no step %s", name)
	return nil
}

// The kpack the platform installs is the one the steps were read from.
func TestTheBuildPodIsOfTheInstalledKpack(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/components/kpack/base/release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "version: "+kpackVersion+"\n") {
		t.Errorf("the installed kpack is not %s: make its build pod again (shpyrd-spec-011)", kpackVersion)
	}
}

// Every step reads and writes the analysis on its own volume, and only the
// first, restore and the last may write there.
func TestTheAnalysisIsReadOnlyForTheStepsBetween(t *testing.T) {
	before := kpackPod(t)
	out := applyPatch(t, kpackPod(t))
	volumes := 0
	for _, v := range out.Spec.Volumes {
		if v.Name == AnalysisVolume {
			volumes++
			if v.EmptyDir == nil {
				t.Errorf("volume = %+v", v)
			}
		}
	}
	if volumes != 1 || len(out.Spec.Volumes) != len(before.Spec.Volumes)+2 {
		t.Errorf("volumes = %+v", out.Spec.Volumes)
	}
	readOnly := map[string]bool{"analyze": false, "detect": true, "restore": false, "build": true, "export": false}
	for _, c := range append(append([]corev1.Container{}, out.Spec.InitContainers...), out.Spec.Containers...) {
		var mounts []corev1.VolumeMount
		for _, m := range c.VolumeMounts {
			if m.Name == AnalysisVolume {
				mounts = append(mounts, m)
			}
		}
		ro, has := readOnly[c.Name]
		if !has {
			if len(mounts) != 0 {
				t.Errorf("%s has the analysis: %+v", c.Name, mounts)
			}
			continue
		}
		if len(mounts) != 1 || mounts[0].ReadOnly != ro || mounts[0].SubPath != "" {
			t.Errorf("%s: mounts = %+v, want one, read only %v", c.Name, mounts, ro)
			continue
		}
		file := ""
		for _, e := range c.Env {
			if e.Name == analysisEnv {
				file = e.Value
			}
		}
		if path.Dir(file) != mounts[0].MountPath {
			t.Errorf("%s: %s = %q, outside %s", c.Name, analysisEnv, file, mounts[0].MountPath)
		}
		args := strings.Join(c.Args, " ")
		if strings.Contains(args, "/layers/analyzed.toml") || !ro && !strings.Contains(args, "-analyzed="+file) {
			t.Errorf("%s: args = %s", c.Name, args)
		}
		// Nothing else of the step changed: the trust bundle and this.
		was := step(t, before, c.Name)
		if len(c.Args) != len(was.Args) || len(c.VolumeMounts) != len(was.VolumeMounts)+2 || len(c.Env) != len(was.Env)+2 {
			t.Errorf("%s: %d args, %d mounts, %d variables, from %d, %d, %d", c.Name, len(c.Args), len(c.VolumeMounts), len(c.Env), len(was.Args), len(was.VolumeMounts), len(was.Env))
		}
	}
	if again := mustPatch(t, &out); len(again) != 0 {
		t.Errorf("second patch = %+v", again)
	}
}

// A build pod with other steps is refused, never run as it came.
func TestABuildPodWithUnknownStepsIsRefused(t *testing.T) {
	export := func(p *corev1.Pod) *corev1.Container { return step(t, p, "export") }
	for name, change := range map[string]func(*corev1.Pod){
		"export names no analysis": func(p *corev1.Pod) {
			c := export(p)
			for i, a := range c.Args {
				if strings.HasPrefix(a, analysisArg) {
					c.Args = append(c.Args[:i:i], c.Args[i+1:]...)
					break
				}
			}
		},
		"export names it twice":           func(p *corev1.Pod) { c := export(p); c.Args = append(c.Args, "-analyzed=/layers/other.toml") },
		"export names it in another form": func(p *corev1.Pod) { c := export(p); c.Args = append(c.Args, "--analyzed=/layers/other.toml") },
		"export names it in two words":    func(p *corev1.Pod) { c := export(p); c.Args = append(c.Args, "-analyzed", "/layers/other.toml") },
		"export has another name":         func(p *corev1.Pod) { export(p).Name = "publish" },
		"build names the file": func(p *corev1.Pod) {
			c := step(t, p, "build")
			c.Args = append(c.Args, "-analyzed=/layers/analyzed.toml")
		},
		"a variable names the file": func(p *corev1.Pod) {
			c := step(t, p, "build")
			c.Env = append(c.Env, corev1.EnvVar{Name: analysisEnv, Value: "/layers/analyzed.toml"})
		},
	} {
		pod := kpackPod(t)
		change(pod)
		if ops, err := Patch(pod, "shpyrd-ca-bundle"); err == nil {
			t.Errorf("%s: %d operations, want a refusal", name, len(ops))
		}
	}

	s, err := New(Options{Addr: ":0", TLSDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	pod := kpackPod(t)
	export(pod).Name = "publish"
	raw, _ := json.Marshal(pod)
	body, _ := json.Marshal(admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{UID: "abc", Object: runtime.RawExtension{Raw: raw}}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/build-pod", bytes.NewReader(body)))
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	// Invalid is what ends the build with the message.
	if out.Response == nil || out.Response.Allowed || out.Response.Patch != nil || out.Response.Result == nil || out.Response.Result.Reason != metav1.StatusReasonInvalid || out.Response.Result.Code != http.StatusUnprocessableEntity || !strings.Contains(out.Response.Result.Message, "does not run") {
		t.Errorf("response = %+v", out.Response)
	}
}

// kpack's rebase makes no analysis: its pod gets the trust bundle alone.
func TestARebasePodHasNoAnalysis(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "rebase", Args: []string{"--run-image", "x"}}},
		Containers:     []corev1.Container{{Name: "completion"}},
	}}
	out := applyPatch(t, pod)
	if len(out.Spec.Volumes) != 1 || out.Spec.Volumes[0].Name != VolumeName {
		t.Errorf("volumes = %+v", out.Spec.Volumes)
	}
}
