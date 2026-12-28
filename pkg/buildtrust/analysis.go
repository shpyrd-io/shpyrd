package buildtrust

import (
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// The analysis (shpyrd-spec-011): the first step of a build writes down the
// base image and the previous image, and the last one makes the image from
// what it reads there. kpack keeps that file with the layers, which every
// step writes. Here it gets a volume of its own, which the steps between
// may only read.

const (
	// AnalysisVolume is the pod volume that holds the analysis.
	AnalysisVolume = "shpyrd-analysis"
	// AnalysisPath is where it is mounted.
	AnalysisPath = "/shpyrd/analysis"
	// analysisFile is the analysis itself.
	analysisFile = AnalysisPath + "/analyzed.toml"
	// analysisArg is the lifecycle's flag that names the file, and
	// analysisEnv the variable read by a step that has no such flag at
	// kpack's platform API.
	analysisArg = "-analyzed="
	analysisEnv = "CNB_ANALYZED_PATH"
)

// errUnknownSteps refuses a build pod whose steps are not those this file
// was written for: running it would leave the analysis where every step
// writes it.
var errUnknownSteps = errors.New("the steps of this build pod are not the ones the platform knows, so it does not run: the kpack version and shpyrd's do not match")

// keepAnalysis changes the pod so that the analysis is on its own volume and
// returns the patch. A pod without a build step (kpack's rebase) has no
// analysis to keep.
func keepAnalysis(pod *corev1.Pod) ([]Operation, error) {
	lists := []struct {
		path string
		of   []corev1.Container
	}{{"/spec/initContainers", pod.Spec.InitContainers}, {"/spec/containers", pod.Spec.Containers}}
	steps := map[string]int{}
	for _, l := range lists {
		for _, c := range l.of {
			steps[c.Name]++
		}
	}
	if steps["build"] == 0 {
		return nil, nil
	}
	for _, name := range []string{"analyze", "detect", "restore", "build", "export"} {
		if steps[name] != 1 {
			return nil, errUnknownSteps
		}
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == AnalysisVolume {
			return nil, nil // patched already
		}
	}
	var ops []Operation
	for _, l := range lists {
		for i := range l.of {
			c := &l.of[i]
			writes := c.Name == "analyze" || c.Name == "restore" || c.Name == "export"
			named := 0
			for j, a := range c.Args {
				if strings.HasPrefix(a, "--analyzed") || strings.HasPrefix(a, "-analyzed") && !strings.HasPrefix(a, analysisArg) {
					return nil, errUnknownSteps
				}
				if strings.HasPrefix(a, analysisArg) {
					named++
					c.Args[j] = analysisArg + analysisFile
				}
			}
			switch {
			case writes && named == 1:
				ops = append(ops, Operation{Op: "add", Path: fmt.Sprintf("%s/%d/args", l.path, i), Value: c.Args})
			case named != 0 || writes:
				return nil, errUnknownSteps
			case c.Name != "detect" && c.Name != "build":
				continue
			}
			for _, e := range c.Env {
				if e.Name == analysisEnv {
					return nil, errUnknownSteps
				}
			}
			c.Env = append(c.Env, corev1.EnvVar{Name: analysisEnv, Value: analysisFile})
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: AnalysisVolume, MountPath: AnalysisPath, ReadOnly: !writes})
			ops = append(ops,
				Operation{Op: "add", Path: fmt.Sprintf("%s/%d/env", l.path, i), Value: c.Env},
				Operation{Op: "add", Path: fmt.Sprintf("%s/%d/volumeMounts", l.path, i), Value: c.VolumeMounts})
		}
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: AnalysisVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	return append(ops, Operation{Op: "add", Path: "/spec/volumes", Value: pod.Spec.Volumes}), nil
}
