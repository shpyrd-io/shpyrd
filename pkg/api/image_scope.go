package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/internal/controller"
	"github.com/shpyrd-io/shpyrd/pkg/ids"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/install"
)

// Which images a project may run from the platform registry (the rule is
// pkg/imagescope; the controller applies it to every App too). Every write
// of spec.image through the API passes it: setSpecImage is the only
// assignment (TestSpecImageAssignedOnlyByTheFunnel), and mutateApp judges
// every image a mutation changes. Deploy and rollback judge theirs
// themselves, so an image the App already holds is judged too.

// imageRefusal is why an image write is refused, with its status.
type imageRefusal struct {
	status int
	err    error
}

func (r *imageRefusal) Error() string { return r.err.Error() }

// setSpecImage is how handlers change spec.image; the funnel judges the
// result.
func setSpecImage(spec *shpyrdv1.AppSpec, image string) { spec.Image = image }

// platformRegistry is the registry the platform pushes built images to.
func (s *Server) platformRegistry() string {
	if v := s.vars(install.VarRegistryHost); v != "" {
		return v
	}
	return controller.Config{}.Defaults().RegistryHost
}

// newImageRecord is the record of a project's repositories for the
// workspace id and the App name.
func newImageRecord(workspaceID, name string) imagescope.Record {
	return imagescope.NewRecord(ids.Short(workspaceID), name)
}

// imageScope is what the project may run from the platform registry,
// from the record on its namespace; a namespace without one (not yet
// visited by the controller) is judged by the project's own workspace and
// name, as the controller would record them.
func (s *Server) imageScope(ctx context.Context, app *shpyrdv1.App) (imagescope.Scope, *imageRefusal) {
	scope := imagescope.Scope{Registry: s.platformRegistry(), CacheRegistry: s.vars(install.VarBuildCacheRegistry)}
	ns := &corev1.Namespace{}
	err := s.apps.Get(ctx, types.NamespacedName{Name: app.Namespace}, ns)
	if err != nil && !apierrors.IsNotFound(err) {
		return scope, &imageRefusal{http.StatusBadGateway, errors.New("could not check the project's image repositories: try again")}
	}
	if v, ok := ns.Annotations[imagescope.AnnotationRepositories]; ok {
		rec, err := imagescope.Decode(v)
		if err != nil {
			return scope, &imageRefusal{http.StatusBadGateway, err}
		}
		scope.Record = rec
		return scope, nil
	}
	ws, err := s.store.Workspace(ctx, s.workspaceOfApp(ctx, app))
	if err != nil {
		return scope, &imageRefusal{http.StatusBadGateway, errors.New("could not check the project's image repositories: try again")}
	}
	scope.Record = newImageRecord(ws.ID, app.Name)
	return scope, nil
}

// vetImage judges an image the project is to run: one on another registry
// host is not judged; one on the platform registry must be in the
// project's own or the shared repositories. With ownOnly, in the project's
// own.
func (s *Server) vetImage(ctx context.Context, app *shpyrdv1.App, image string, ownOnly bool) *imageRefusal {
	if on, _ := imagescope.Classify(s.platformRegistry(), image, nil); image == "" || !on {
		return nil
	}
	scope, refusal := s.imageScope(ctx, app)
	if refusal != nil {
		return refusal
	}
	if ownOnly && !scope.Owns(image) {
		return &imageRefusal{http.StatusBadRequest, errors.New("the image is not in this project's repository; deploy an image of this project's repository or build from source")}
	}
	if !ownOnly && !scope.Runs(image) {
		return &imageRefusal{http.StatusBadRequest, fmt.Errorf("the image is on the platform registry outside this project's repositories: %s", scope.Allowed())}
	}
	return nil
}

// vetAppImage is the funnel's step in mutateApp: when the mutation changed
// spec.image, judge it.
func (s *Server) vetAppImage(c *gin.Context, app *shpyrdv1.App, before string) error {
	if app.Spec.Image == before {
		return nil
	}
	if refusal := s.vetImage(c.Request.Context(), app, app.Spec.Image, false); refusal != nil {
		abort(c, refusal.status, refusal)
		return refusal
	}
	return nil
}
