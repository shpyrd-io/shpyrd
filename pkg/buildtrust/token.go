package buildtrust

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// dropAPIToken takes the credential of the cluster's API out of a build pod
// (shpyrd-spec-011) and returns the patch: no step of a build calls the API,
// and one of them runs the project's own commands. The API server's
// ServiceAccount plugin mounted it before the webhooks, and runs again after
// them, so the pod says too that it wants none. A token for someone else (its
// audience says whom: a cloud's registry) stays.
func dropAPIToken(pod *corev1.Pod) []Operation {
	var ops []Operation
	gone := map[string]bool{}
	// Backwards: what was removed does not move what is still to be.
	for i := len(pod.Spec.Volumes) - 1; i >= 0; i-- {
		v := pod.Spec.Volumes[i]
		if v.Projected == nil || !slices.ContainsFunc(v.Projected.Sources, func(s corev1.VolumeProjection) bool {
			return s.ServiceAccountToken != nil && s.ServiceAccountToken.Audience == ""
		}) {
			continue
		}
		gone[v.Name] = true
		pod.Spec.Volumes = slices.Delete(pod.Spec.Volumes, i, i+1)
		ops = append(ops, Operation{Op: "remove", Path: fmt.Sprintf("/spec/volumes/%d", i)})
	}
	if len(gone) == 0 {
		return nil
	}
	no := false
	pod.Spec.AutomountServiceAccountToken = &no
	ops = append(ops, Operation{Op: "add", Path: "/spec/automountServiceAccountToken", Value: false})
	for _, l := range []struct {
		path string
		of   []corev1.Container
	}{{"/spec/initContainers", pod.Spec.InitContainers}, {"/spec/containers", pod.Spec.Containers}} {
		for i := range l.of {
			mounts := l.of[i].VolumeMounts
			for j := len(mounts) - 1; j >= 0; j-- {
				if gone[mounts[j].Name] {
					mounts = slices.Delete(mounts, j, j+1)
					ops = append(ops, Operation{Op: "remove", Path: fmt.Sprintf("%s/%d/volumeMounts/%d", l.path, i, j)})
				}
			}
			l.of[i].VolumeMounts = mounts
		}
	}
	return ops
}
