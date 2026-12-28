package buildtrust

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// withToken is the pod as the webhook gets it: the API server's
// ServiceAccount plugin mounted a token in every container.
func withToken(pod *corev1.Pod) *corev1.Pod {
	seconds := int64(3607)
	projected := func(name string, sources ...corev1.VolumeProjection) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: sources}}}
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes,
		projected("kube-api-access-x7k2p",
			corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{ExpirationSeconds: &seconds, Path: "token"}},
			corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}}}),
		projected("registry-token",
			corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: "registry.example.test", Path: "token"}}))
	for _, of := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range of {
			of[i].VolumeMounts = append(of[i].VolumeMounts,
				corev1.VolumeMount{Name: "kube-api-access-x7k2p", ReadOnly: true, MountPath: "/var/run/secrets/kubernetes.io/serviceaccount"},
				corev1.VolumeMount{Name: "registry-token", ReadOnly: true, MountPath: "/var/run/secrets/registry"})
		}
	}
	return pod
}

// No step of a build has the API's token, a build's or a rebase's, and
// everything else of the pod is as if it had never been there.
func TestABuildPodHasNoAPIToken(t *testing.T) {
	rebase := func() *corev1.Pod {
		pod := kpackPod(t)
		pod.Spec.InitContainers = nil
		pod.Spec.Containers[0].Name = "rebase"
		return pod
	}
	for what, pod := range map[string]func() *corev1.Pod{"a build": func() *corev1.Pod { return kpackPod(t) }, "a rebase": rebase} {
		out := applyPatch(t, withToken(pod()))
		if a := out.Spec.AutomountServiceAccountToken; a == nil || *a {
			t.Errorf("%s: automount = %v: the plugin mounts it again", what, a)
		}
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), "kube-api-access") {
			t.Errorf("%s keeps the token: %s", what, raw)
		}
		containers := append(append([]corev1.Container{}, out.Spec.InitContainers...), out.Spec.Containers...)
		if n := strings.Count(string(raw), "/var/run/secrets/registry"); n != len(containers) {
			t.Errorf("%s: the token of another service is in %d of %d containers", what, n, len(containers))
		}
		// The same pod, had the API server mounted neither.
		clean := applyPatch(t, pod())
		for i, c := range append(append([]corev1.Container{}, clean.Spec.InitContainers...), clean.Spec.Containers...) {
			var got []corev1.VolumeMount
			for _, m := range containers[i].VolumeMounts {
				if m.Name != "registry-token" {
					got = append(got, m)
				}
			}
			a, _ := json.Marshal(got)
			b, _ := json.Marshal(c.VolumeMounts)
			if string(a) != string(b) {
				t.Errorf("%s: %s mounts %s, want %s", what, c.Name, a, b)
			}
		}
		if again := mustPatch(t, &out); len(again) != 0 {
			t.Errorf("%s: second patch = %+v", what, again)
		}
	}
}
