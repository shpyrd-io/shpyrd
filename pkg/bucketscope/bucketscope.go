// Package bucketscope is the rule for which bucket's objects another bucket
// may serve through an alias: only those of a bucket that a project of the
// same workspace made for its app.
//
// The API judges what a restore asks for and the controller judges every
// alias before it reaches the store; both call Source, so the two cannot
// disagree on whose a logical bucket is.
package bucketscope

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/objectstore"
)

// Refused says a logical bucket is not one the namespace's buckets may
// serve. Reason is for the operator's log: it tells whether the bucket
// exists, so it never goes into an answer.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "bucket not available to this project" }

// IsRefused gives the refusal in err, if it is one; any other error is a
// lookup that failed.
func IsRefused(err error) (*Refused, bool) {
	var r *Refused
	ok := errors.As(err, &r)
	return r, ok
}

// Serves says the logical bucket has no files of its own: it serves those
// of the bucket its alias names, which is the one to ask for. To who does
// not follow it, it is a refusal.
type Serves struct{ Bucket *shpyrdv1.ObjectBucket }

func (s *Serves) Error() string { return s.Unwrap().Error() }
func (s *Serves) Unwrap() error { return &Refused{"the bucket serves another bucket's files"} }

// DatabaseBackups reports whether the platform made this bucket for one of
// the project's databases: the "<db>-backups" bucket of RFC-0038, which the
// Postgres controller creates with itself as the controller owner. Its
// contents are the database's own archive, kept or dropped with the
// database. The owner reference is the criterion because the controller
// always sets it and nothing a project does can give its own bucket a
// database for an owner.
func DatabaseBackups(b *shpyrdv1.ObjectBucket) bool {
	for _, o := range b.OwnerReferences {
		if o.Kind == "Postgres" && strings.HasPrefix(o.APIVersion, shpyrdv1.GroupVersion.Group+"/") {
			return true
		}
	}
	return false
}

// Platform says the bucket is the platform's own business: never served to
// a project, listed or restored as one of its buckets.
func Platform(b *shpyrdv1.ObjectBucket) bool { return b.PlatformBucket() || DatabaseBackups(b) }

// Source is the bucket whose objects live under logical, when the buckets
// of namespace may serve them. The workspaces compared are those the two
// namespaces have: the one recorded when the platform made the project,
// and the one it is labelled with now, where defaultWorkspace is that of a
// namespace without the label. Both must agree.
func Source(ctx context.Context, r client.Reader, namespace, logical, defaultWorkspace string) (*shpyrdv1.ObjectBucket, error) {
	var all shpyrdv1.ObjectBucketList
	if err := r.List(ctx, &all); err != nil {
		return nil, fmt.Errorf("list buckets: %w", err)
	}
	var source *shpyrdv1.ObjectBucket
	for i := range all.Items {
		if b := &all.Items[i]; objectstore.LogicalBucketName(b.Namespace, b.Name) == logical {
			source = b
			break
		}
	}
	switch {
	case source == nil:
		return nil, &Refused{"no bucket has this name"}
	case Platform(source):
		return nil, &Refused{"the bucket is the platform's"}
	case !source.DeletionTimestamp.IsZero():
		return nil, &Refused{"the bucket is being deleted"}
	}
	from, err := workspaceOf(ctx, r, source.Namespace, defaultWorkspace)
	if err != nil {
		return nil, err
	}
	to, err := workspaceOf(ctx, r, namespace, defaultWorkspace)
	if err != nil {
		return nil, err
	}
	if !from.same(to) {
		return nil, &Refused{"the bucket is of another workspace"}
	}
	if source.Spec.Alias != "" {
		// The store follows one alias, not two: the files are not here.
		return nil, &Serves{source}
	}
	return source, nil
}

type workspace struct{ recorded, slug, id string }

// same compares the recorded workspace and the slugs, and the ids when
// both namespaces have one. Without a record nothing is the same.
func (w workspace) same(o workspace) bool {
	return w.recorded != "" && w.recorded == o.recorded && w.slug != "" && w.slug == o.slug && (w.id == "" || o.id == "" || w.id == o.id)
}

func workspaceOf(ctx context.Context, r client.Reader, namespace, defaultWorkspace string) (workspace, error) {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: namespace}, ns); apierrors.IsNotFound(err) {
		return workspace{}, &Refused{"the project's namespace is gone"}
	} else if err != nil {
		return workspace{}, fmt.Errorf("read namespace: %w", err)
	}
	w := workspace{slug: ns.Labels[shpyrdv1.LabelWorkspace], id: ns.Labels[shpyrdv1.LabelWorkspaceID]}
	if rec, err := imagescope.Decode(ns.Annotations[imagescope.AnnotationRepositories]); err == nil {
		w.recorded = rec.WorkspaceKey()
	}
	if w.slug == "" {
		w.slug = defaultWorkspace
	}
	return w, nil
}
