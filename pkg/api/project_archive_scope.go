package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/authz"
	"github.com/shpyrd-io/shpyrd/pkg/bucketscope"
	"github.com/shpyrd-io/shpyrd/pkg/install"
	"github.com/shpyrd-io/shpyrd/pkg/objectstore"
	"github.com/shpyrd-io/shpyrd/pkg/project"
)

// Whose files a restored bucket serves (the rule is pkg/bucketscope; the
// controller applies it to every alias too). The archive only names a
// bucket: the platform finds it, and the person restoring must be able to
// administer the project that holds it.

// errArchiveBucket is the one answer for a bucket the restore may not
// serve, whatever the reason.
func errArchiveBucket(name string) error {
	return fmt.Errorf("bucket %s: this archive does not carry its files, and they are not in a bucket of this workspace that you administer; restore an archive exported with files, or create an empty bucket of this name in the project first to restore without them", name)
}

// archiveAlias is the logical bucket a bucket of the archive would serve
// in app's namespace, "" when it serves its own: its files are in the
// archive, there is no gateway, or the archive names the bucket itself
// (by its name in the gateway or in a store without one).
func (s *Server) archiveAlias(app *shpyrdv1.App, b archivedBucket) string {
	own := &shpyrdv1.ObjectBucket{}
	own.Namespace, own.Name = app.Namespace, b.Name
	if b.Files || s.vars(install.VarGatewayBucket) == "" || b.Logical == objectstore.LogicalBucketName(app.Namespace, b.Name) || b.Logical == own.BucketName() {
		return ""
	}
	return b.Logical
}

// vetArchiveBuckets judges every bucket the archive names: none is the
// platform's, and one made to serve another's files follows the rule. It
// records the aliases it accepts, createArchiveResources writes no other, and
// answers the request itself when it refuses.
func (s *Server) vetArchiveBuckets(c *gin.Context, app *shpyrdv1.App, m *projectArchiveMetadata) bool {
	ctx := c.Request.Context()
	for _, b := range m.Buckets {
		alias, serves := s.archiveAlias(app, b), ""
		// A bucket the project already has is kept as it is, when it is
		// the project's.
		kept := &shpyrdv1.ObjectBucket{}
		err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: b.Name}, kept)
		switch {
		case err == nil && bucketscope.Platform(kept):
			err = &bucketscope.Refused{Reason: "the project's bucket of this name is the platform's"}
		case err == nil:
			continue
		case apierrors.IsNotFound(err) && alias == "":
			continue
		case apierrors.IsNotFound(err):
			serves, err = s.vetArchiveBucket(c, app, alias)
		}
		if refused, ok := bucketscope.IsRefused(err); ok {
			s.log.Warn("restore refused: the archive names a bucket this project may not serve", "namespace", app.Namespace, "bucket", b.Name, "reason", refused.Reason)
			s.audit(c, project.SlugOf(app), "project.restore.refused", project.SlugOf(app), "bucket "+b.Name+" is not one this restore may serve")
			abort(c, http.StatusConflict, errArchiveBucket(b.Name))
			return false
		}
		if err != nil {
			s.log.Error("could not check the buckets of an archive", "namespace", app.Namespace, "bucket", b.Name, "err", err.Error())
			abort(c, http.StatusBadGateway, errors.New("could not check the archive's buckets: try again"))
			return false
		}
		if m.aliases == nil {
			m.aliases = map[string]string{}
		}
		m.aliases[alias] = serves
	}
	return true
}

// vetArchiveBucket judges one bucket the archive names and answers the
// bucket its files are in: that one, or the one it serves itself, judged the
// same.
func (s *Server) vetArchiveBucket(c *gin.Context, app *shpyrdv1.App, logical string) (string, error) {
	ctx := c.Request.Context()
	for range 2 {
		source, err := bucketscope.Source(ctx, s.apps, app.Namespace, logical, s.defaultSlug(ctx))
		var serves *bucketscope.Serves
		if errors.As(err, &serves) {
			source = serves.Bucket
		} else if err != nil {
			return "", err
		}
		ok, err := s.administersNamespace(ctx, c, source.Namespace)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", &bucketscope.Refused{Reason: "the person does not administer the bucket's project"}
		}
		if serves == nil {
			return logical, nil
		}
		logical = source.Spec.Alias
	}
	return "", &bucketscope.Refused{Reason: "the bucket serves one that serves another"}
}

// administersNamespace says whether the caller may do to the namespace's
// project what an export or a restore of it asks for. A namespace without
// an App answers to those who may do it on every project.
func (s *Server) administersNamespace(ctx context.Context, c *gin.Context, namespace string) (bool, error) {
	roles, err := s.rolesOf(c)
	if err != nil {
		return false, err
	}
	var apps shpyrdv1.AppList
	if err := s.apps.List(ctx, &apps, client.InNamespace(namespace)); err != nil {
		return false, err
	}
	if len(apps.Items) == 0 {
		return roles.Can(authz.ProjectDestroy, ""), nil
	}
	for i := range apps.Items {
		if !roles.Can(authz.ProjectDestroy, projectGrantKey(&apps.Items[i])) {
			return false, nil
		}
	}
	return true, nil
}
