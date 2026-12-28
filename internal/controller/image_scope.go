package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
)

// Which images a project runs from the platform registry: only those of its
// own repositories and of the shared ones. The repositories of a project are
// recorded on its Namespace (imagescope.AnnotationRepositories), which a
// project's roles cannot write: written at creation by the API, or once by
// the controller for a namespace without the record, and never again from
// the App. Every step that picks an image, a previous release or a
// repository to push to is judged against that record.

const (
	// reasonImageNotAllowed is the reason of the conditions of an App that
	// names an image, or builds into a repository, its project may not use.
	reasonImageNotAllowed = "ImageNotAllowed"
	// conditionRollback records that a requested rollback was not carried
	// out.
	conditionRollback = "Rollback"
)

// errScopeUnread is a record of another namespace that cannot be read: these
// repositories may be that one's. It says nothing against this project.
var errScopeUnread = errors.New("this project's image repositories cannot be recorded now: contact the platform operator")

var errScopeRecorded = errors.New("this project's image repositories are recorded for another project: contact the platform operator")

// ownRecord is the record of the App's own repositories as its labels give
// them now.
func (r *AppReconciler) ownRecord(app *shpyrdv1.App) (imagescope.Record, error) {
	tag, err := r.Config.imageTag(app)
	if err != nil {
		return imagescope.Record{}, err
	}
	return imagescope.Record{
		Image: strings.TrimPrefix(tag, r.Config.RegistryHost+"/"),
		Cache: imagescope.CachePath(r.Config.workspaceKey(app), app.Name),
	}, nil
}

// imageScope is what the App's project may run from the platform registry,
// from the record on its namespace. A namespace without the record is given
// it, once, from the App as it is then, unless another namespace already
// records those repositories. A namespace that does not exist (tests) has no
// record to keep: the App's own state stands in for it.
func (r *AppReconciler) imageScope(ctx context.Context, app *shpyrdv1.App) (imagescope.Scope, error) {
	scope := imagescope.Scope{Registry: r.Config.RegistryHost, CacheRegistry: r.Config.BuildCacheRegistry}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: app.Namespace}, ns); err != nil && !apierrors.IsNotFound(err) {
		return scope, fmt.Errorf("read namespace: %w", err)
	} else if err == nil {
		if v, ok := ns.Annotations[imagescope.AnnotationRepositories]; ok {
			rec, err := imagescope.Decode(v)
			scope.Record = rec
			return scope, err
		}
	}
	rec, err := r.ownRecord(app)
	if err != nil {
		return scope, err
	}
	scope.Record = rec
	if ns.Name == "" || !ns.DeletionTimestamp.IsZero() {
		return scope, nil
	}
	var all corev1.NamespaceList
	if err := r.List(ctx, &all); err != nil {
		return scope, fmt.Errorf("list namespaces: %w", err)
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.Name == ns.Name {
			continue
		}
		if v, ok := other.Annotations[imagescope.AnnotationRepositories]; ok {
			o, err := imagescope.Decode(v)
			if err != nil {
				return scope, errScopeUnread
			}
			if o.Overlaps(rec) {
				return scope, errScopeRecorded
			}
		}
	}
	patch := client.MergeFromWithOptions(ns.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if ns.Annotations == nil {
		ns.Annotations = map[string]string{}
	}
	ns.Annotations[imagescope.AnnotationRepositories] = rec.Encode()
	if err := r.Patch(ctx, ns, patch); err != nil {
		return scope, fmt.Errorf("record image repositories: %w", err)
	}
	return scope, nil
}

// scopeOutcome is the judgement of one reconcile: what the project may run,
// or why that is not known.
type scopeOutcome struct {
	scope imagescope.Scope
	err   error
}

// onRegistry says the image is on the platform registry, which is where
// the rule applies.
func (r *AppReconciler) onRegistry(image string) bool {
	on, _ := imagescope.Classify(r.Config.RegistryHost, image, nil)
	return on
}

// imageRefusal is the sentence that says why the App's image may not run,
// "" when it may. An error is a scope that could not be read.
func (r *AppReconciler) imageRefusal(app *shpyrdv1.App, so scopeOutcome, image string) (string, error) {
	if image == "" || !r.onRegistry(image) {
		return "", nil
	}
	if so.err != nil {
		return "", so.err
	}
	if so.scope.Runs(image) {
		return "", nil
	}
	return "The image is on the platform registry outside this project's repositories, so it is not deployed: " + so.scope.Allowed() + ".", nil
}

// buildRefusal is the sentence that says why the App's source is not
// built: the repositories its builds would write to are not the ones
// recorded for its namespace.
func (r *AppReconciler) buildRefusal(app *shpyrdv1.App, so scopeOutcome) (string, error) {
	if so.err != nil {
		return "", so.err
	}
	rec, err := r.ownRecord(app)
	if err != nil {
		return "", err
	}
	if rec.Image == so.scope.Record.Image && (r.Config.BuildCacheRegistry == "" || rec.Cache == so.scope.Record.Cache) {
		return "", nil
	}
	return "The project's source is not built: its builds would be pushed to a repository other than the one recorded for the project. Contact the platform operator.", nil
}

// refuseImage is the App's status when its image, or its build, is refused:
// failed, with the reason; nothing is created or updated and what was
// running is left as it was.
func (r *AppReconciler) refuseImage(app *shpyrdv1.App, msg string) outcome {
	app.Status.Phase = shpyrdv1.PhaseFailed
	app.Status.Message = msg
	setCondition(app, shpyrdv1.ConditionBuilt, metav1.ConditionFalse, reasonImageNotAllowed, msg)
	setCondition(app, shpyrdv1.ConditionReady, metav1.ConditionFalse, reasonImageNotAllowed, msg)
	r.Recorder.Event(app, corev1.EventTypeWarning, reasonImageNotAllowed, msg)
	return outcome{}
}

// rollbackRefusal is the sentence that says a requested rollback was not
// carried out, "" when it is.
func rollbackRefusal(app *shpyrdv1.App, so scopeOutcome, n int) string {
	rel := app.ReleaseByNumber(n)
	if rel == nil || so.err != nil || so.scope.Owns(rel.Image) {
		return ""
	}
	return fmt.Sprintf("The rollback to v%d was not carried out: its image is not in this project's repository. Deploy an image of this project's repository or build from source.", n)
}

// noteRollback puts a refused rollback in the status, and removes the
// note when a rollback is carried out.
func noteRollback(app *shpyrdv1.App, refused string) {
	if refused == "" {
		meta.RemoveStatusCondition(&app.Status.Conditions, conditionRollback)
		return
	}
	setCondition(app, conditionRollback, metav1.ConditionFalse, reasonImageNotAllowed, refused)
	app.Status.Message = refused + " " + app.Status.Message
}

// dropForeignStale leaves in the stale images only those the project owns:
// the registry's deletes are made with the platform's credential. It is
// called only when the scope is known.
func (r *AppReconciler) dropForeignStale(app *shpyrdv1.App, so scopeOutcome) {
	kept := app.Status.StaleImages[:0:0]
	for _, img := range app.Status.StaleImages {
		if so.scope.Owns(img) {
			kept = append(kept, img)
		}
	}
	app.Status.StaleImages = kept
}

// ownsRelease says a previous release may be run again: its image is on
// another registry, or in the project's own repositories. When the scope is
// not known, a release on the platform registry may not.
func ownsRelease(so scopeOutcome, rel *shpyrdv1.Release) bool {
	if on, _ := imagescope.Classify(so.scope.Registry, rel.Image, nil); !on {
		return true
	}
	return so.err == nil && so.scope.Owns(rel.Image)
}
