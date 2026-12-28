package install

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
)

// The registry's gate (shpyrd-spec-012) is a command of the server image.
// It is installed with an image that has it, and one a cluster has is not
// taken out for the lack of such an image.

// registryGateContainer is the gate in the registry's pod.
const registryGateContainer = "gate"

// serverImageHasGate says the server image this run installs is known to
// have the gate: of the project's own images, one tagged as a release as
// new as this CLI. An image of the operator's own is theirs to know.
func serverImageHasGate(vars map[string]string) bool {
	release := releaseTagRe.MatchString(vars[VarVersion])
	image := vars[VarServerImage]
	if image == "" {
		return release
	}
	rest, public := strings.CutPrefix(image, ServerImageRepo)
	if !public || rest != "" && rest[0] != ':' && rest[0] != '@' {
		return true
	}
	tag, _, _ := strings.Cut(strings.TrimPrefix(rest, ":"), "@")
	if !release || !releaseTagRe.MatchString(tag) {
		return false
	}
	named, err := version.ParseSemantic(tag)
	if err != nil {
		return false
	}
	own, err := version.ParseSemantic(vars[VarVersion])
	return err == nil && named.AtLeast(own)
}

// keepRegistryGate leaves the gate where it is when this run would install
// the registry without it for the lack of an image: with the image it runs.
// Without the gate every project would be given the platform's credential
// again. An operator who wants that says so (VarRegistryGate).
func (e *Engine) keepRegistryGate(ctx context.Context) error {
	if e.vars[VarRegistryGate] == "true" || e.opts.Vars[VarRegistryGate] != "" || e.vars[VarRegistryIP] == "" {
		return nil
	}
	dep, err := e.kube.Kube.AppsV1().Deployments(e.SystemNamespace()).Get(ctx, "registry", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the registry: %w", err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name == registryGateContainer {
			e.vars[VarRegistryGate], e.vars[VarRegistryGateImage] = "true", c.Image
			e.rep.Step("registry", "keeping the gate as it is, with the image "+c.Image+": the server image of this run may not have it")
		}
	}
	return nil
}
