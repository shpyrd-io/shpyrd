package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/install"
	"github.com/shpyrd-io/shpyrd/pkg/registry"
	"github.com/shpyrd-io/shpyrd/pkg/registrygate"
)

// The registry's credentials. The installer stores the platform's once, in
// the system namespace. Every project gets a Secret of the same name and a
// build ServiceAccount that links it, so its builds push with it and its
// instances pull with it. On the registry the platform runs, what it holds
// is the project's own credential, which reaches the project's repositories
// (shpyrd-spec-012); on another registry it is the one the operator gave.

// gateContainer is the container of the registry's pod that limits a
// project's credential (deploy/components/registry/gate).
const gateContainer = "gate"

// gateState is whether the registry takes a project's credential now.
type gateState int

const (
	gateAbsent   gateState = iota // it knows only the platform's
	gateChanging                  // some replica may not have the gate
	gateReady
)

func gateOf(dep *appsv1.Deployment) gateState {
	if !slices.ContainsFunc(dep.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return c.Name == gateContainer }) {
		return gateAbsent
	}
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = max(*dep.Spec.Replicas, 1)
	}
	st := dep.Status
	if st.ObservedGeneration >= dep.Generation && st.UpdatedReplicas == replicas && st.ReadyReplicas == replicas && st.Replicas == replicas {
		return gateReady
	}
	return gateChanging
}

// registryGate reads the state of the registry the platform runs. One it
// does not run has no gate.
func (r *AppReconciler) registryGate(ctx context.Context) (gateState, error) {
	if !r.Config.RegistryDeletes {
		return gateAbsent, nil
	}
	dep := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Config.SystemNamespace, Name: registryDeploymentName}, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return gateAbsent, nil
		}
		return gateAbsent, fmt.Errorf("read the registry: %w", err)
	}
	return gateOf(dep), nil
}

// reconcileRegistryCredentials writes the registry Secret of the project's
// namespace; ensureBuildServiceAccount links it. so is what the project may
// run: its credential names the same repositories.
func (r *AppReconciler) reconcileRegistryCredentials(ctx context.Context, app *shpyrdv1.App, so scopeOutcome) error {
	if r.Config.RegistrySecret == "" {
		return nil
	}
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Config.SystemNamespace, Name: r.Config.RegistrySecret}, src); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(nil, "registry credentials not found: run `shpyrd cluster init` with --registry-user and --registry-token-file", "secret", r.Config.SystemNamespace+"/"+r.Config.RegistrySecret)
			return fmt.Errorf("the platform cannot reach its image registry: a fault of the platform, not of the app; its operator is told")
		}
		return fmt.Errorf("get registry credentials: %w", err)
	}
	gate, err := r.registryGate(ctx)
	if err != nil {
		return err
	}
	data := src.Data
	have := &corev1.Secret{}
	if gate != gateAbsent {
		err := r.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: r.Config.RegistrySecret}, have)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("read the project's registry credential: %w", err)
		}
		exists := err == nil
		if exists && gate == gateChanging {
			return nil // what it holds goes on working while the replicas change
		}
		if so.err != nil {
			// Which repositories are the project's is not known: it keeps a
			// credential of its own. The platform's it keeps while the answer
			// may come with the next try, and no longer.
			if exists && !r.holdsProjectCredential(have) && (errors.Is(so.err, errScopeRecorded) || errors.Is(so.err, imagescope.ErrRecord)) {
				return client.IgnoreNotFound(r.Delete(ctx, have))
			}
			return nil
		}
		if data, err = r.projectRegistryData(ctx, app, so.scope.Record, src, have); err != nil {
			return err
		}
	}
	mirror := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: r.Config.RegistrySecret, Namespace: app.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, mirror, func() error {
		mirror.Type = src.Type
		mirror.Labels = mergeMaps(mirror.Labels, map[string]string{shpyrdv1.LabelManagedBy: "shpyrd", shpyrdv1.LabelProject: app.Name})
		mirror.Data = data
		return nil
	}); err != nil {
		return fmt.Errorf("mirror registry credentials: %w", err)
	}
	return nil
}

// registryHostName is the platform registry's host, as a docker
// configuration names it.
func (r *AppReconciler) registryHostName() string {
	host, _, _ := strings.Cut(r.Config.RegistryHost, "/")
	return host
}

func (r *AppReconciler) holdsProjectCredential(sec *corev1.Secret) bool {
	return registrygate.IsProject(registry.FromDockerConfig(r.registryHostName(), sec.Data[corev1.DockerConfigJsonKey]).Username)
}

// projectRegistryData is the docker configuration of one project: its own
// credential for the platform's registry and, for a registry the platform
// used before, the one kept for it: while a release of the project's is
// there, and only to who had it already (have), so that naming an image of
// such a registry gives nobody its credential.
func (r *AppReconciler) projectRegistryData(ctx context.Context, app *shpyrdv1.App, rec imagescope.Record, src, have *corev1.Secret) (map[string][]byte, error) {
	key := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Config.SystemNamespace, Name: install.RegistryProjectKeyName}, key); err != nil {
		return nil, fmt.Errorf("read the key of the projects' registry credentials: %w", err)
	}
	user, password, err := registrygate.Credential(key.Data[install.RegistryProjectKey], rec)
	if err != nil {
		return nil, err
	}
	var cfg, had struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	_ = json.Unmarshal(have.Data[corev1.DockerConfigJsonKey], &had) // none, or not to be read: nothing to keep
	if err := json.Unmarshal(src.Data[corev1.DockerConfigJsonKey], &cfg); err != nil {
		return nil, errors.New("the platform's registry credentials cannot be read")
	}
	images := []string{app.Status.Image}
	for _, rel := range app.Status.Releases {
		images = append(images, rel.Image)
	}
	auths := map[string]any{}
	for host, auth := range cfg.Auths {
		_, kept := had.Auths[host]
		if strings.HasPrefix(r.Config.BuildCacheRegistry+"/", host+"/") || kept && slices.ContainsFunc(images, func(image string) bool { return strings.HasPrefix(image, host+"/") }) {
			auths[host] = auth
		}
	}
	auths[r.registryHostName()] = map[string]string{
		"username": user, "password": password,
		"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + password)),
	}
	out, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		return nil, err
	}
	return map[string][]byte{corev1.DockerConfigJsonKey: out}, nil
}

// registryClient returns a client for the platform registry with the
// credential of the system Secret.
func (r *AppReconciler) registryClient(ctx context.Context) (*registry.Client, error) {
	host, _, _ := registry.SplitReference(r.Config.RegistryHost + "/x")
	var data []byte
	if r.Config.RegistrySecret != "" {
		sec := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: r.Config.SystemNamespace, Name: r.Config.RegistrySecret}, sec); err != nil {
			return nil, fmt.Errorf("registry credentials: %w", err)
		}
		data = sec.Data[corev1.DockerConfigJsonKey]
	}
	cl := registry.FromDockerConfig(host, data)
	cl.HTTP = r.RegistryHTTP
	return cl, nil
}

// pruneImages deletes the images of releases that left the history from the
// in-cluster registry (RFC-0059); what cannot be deleted now stays listed
// for the next reconcile. Blobs are reclaimed by the weekly collection.
func (r *AppReconciler) pruneImages(ctx context.Context, app *shpyrdv1.App) {
	if len(app.Status.StaleImages) == 0 {
		return
	}
	if !r.Config.RegistryDeletes {
		app.Status.StaleImages = nil
		return
	}
	cl, err := r.registryClient(ctx)
	if err != nil {
		log.FromContext(ctx).Info("registry client", "err", err.Error())
		return
	}
	var remaining []string
	for _, img := range app.Status.StaleImages {
		host, repo, digest := registry.SplitReference(img)
		if host != cl.Host || digest == "" {
			continue // another registry, or no digest to delete by
		}
		if err := cl.DeleteManifest(ctx, repo, digest); err != nil {
			log.FromContext(ctx).Info("could not delete stale image", "image", img, "err", err.Error())
			remaining = append(remaining, img)
		}
	}
	app.Status.StaleImages = remaining
}

// registrySecretChanged says a Secret event is the registry credentials, or
// the key the projects' are made with, in the system namespace: every App
// must refresh its own (a rotated one reaches builds and pulls).
func (r *AppReconciler) registrySecretChanged(obj client.Object) bool {
	return r.Config.RegistrySecret != "" && obj.GetNamespace() == r.Config.SystemNamespace &&
		(obj.GetName() == r.Config.RegistrySecret || obj.GetName() == install.RegistryProjectKeyName)
}

// registryGateChanged keeps, of the events of Deployments, those in which
// the registry begins or stops taking the projects' credentials.
var registryGateChanged = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false }, // every App is reconciled at the start
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		was, ok1 := e.ObjectOld.(*appsv1.Deployment)
		is, ok2 := e.ObjectNew.(*appsv1.Deployment)
		return ok1 && ok2 && is.Name == registryDeploymentName && gateOf(was) != gateOf(is) && gateOf(is) != gateChanging
	},
}

// registryToApps requeues every App for the platform's registry.
func (r *AppReconciler) registryToApps(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.Config.SystemNamespace || obj.GetName() != registryDeploymentName {
		return nil
	}
	var apps shpyrdv1.AppList
	if err := r.List(ctx, &apps); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(apps.Items))
	for i := range apps.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&apps.Items[i])})
	}
	return out
}

// Registry is the platform registry's client with the system credential,
// for the workspace reconciler's cascade (#274).
func (r *AppReconciler) Registry(ctx context.Context) (*registry.Client, error) {
	return r.registryClient(ctx)
}
