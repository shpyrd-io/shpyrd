package install

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// autoscalerComponent is the cluster autoscaler's component and Deployment.
const autoscalerComponent = "cluster-autoscaler"

// buildPoolSize is the least and the most nodes of the build pool.
func buildPoolSize(vars map[string]string) (low, high int, err error) {
	low, errLow := strconv.Atoi(vars[VarBuildNodeMinCount])
	high, errHigh := strconv.Atoi(vars[VarBuildNodeMaxCount])
	if errLow != nil || errHigh != nil || low < 1 || high < low {
		return 0, 0, fmt.Errorf("%s=%q and %s=%q: the build pool has at least one node, and at most as many as the second says", VarBuildNodeMinCount, vars[VarBuildNodeMinCount], VarBuildNodeMaxCount, vars[VarBuildNodeMaxCount])
	}
	return low, high, nil
}

// autoscaleBuildPool has the autoscaler size the build pool too
// (shpyrd-spec-013): one more --nodes, next to the apps pool's. Nothing
// changes without VarBuildNodePoolID.
func autoscaleBuildPool(objs []*unstructured.Unstructured, vars map[string]string) error {
	id := vars[VarBuildNodePoolID]
	if id == "" {
		return nil
	}
	low, high, err := buildPoolSize(vars)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if o.GetKind() != "Deployment" || o.GetName() != autoscalerComponent {
			continue
		}
		containers, _, err := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		if err != nil {
			return err
		}
		for _, raw := range containers {
			c, _ := raw.(map[string]interface{})
			command, _, _ := unstructured.NestedStringSlice(c, "command")
			for i, arg := range command {
				if !strings.HasPrefix(arg, "--nodes=") {
					continue
				}
				out := append([]string{}, command[:i+1]...)
				out = append(out, fmt.Sprintf("--nodes=%d:%d:%s", low, high, id))
				if err := unstructured.SetNestedStringSlice(c, append(out, command[i+1:]...), "command"); err != nil {
					return err
				}
				return unstructured.SetNestedSlice(o.Object, containers, "spec", "template", "spec", "containers")
			}
		}
	}
	return fmt.Errorf("%s: no node pool to put the build pool next to", autoscalerComponent)
}
