package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/internal/controller"
	"github.com/shpyrd-io/shpyrd/pkg/authz"
	"github.com/shpyrd-io/shpyrd/pkg/configvars"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/gitauth"
	"github.com/shpyrd-io/shpyrd/pkg/ids"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/project"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// AppSummary is the list view of a project. Image references are reduced
// to their digest so registry internals never surface in the UI.
type AppSummary struct {
	// ID is the project's stable identifier (RFC-0076); empty on a legacy
	// project the controller has not visited yet.
	ID string `json:"id,omitempty"`
	// Slug identifies the project in URLs, the CLI and hostnames.
	Slug string `json:"slug"`
	// DisplayName is the human name; the slug when none was given.
	DisplayName string `json:"displayName"`
	// Description and Featured are the launcher's (RFC-0033).
	Description string `json:"description,omitempty"`
	Featured    bool   `json:"featured,omitempty"`
	// CatalogEntry names the catalog entry the project was installed
	// from, when it was (pkg/catalog).
	CatalogEntry string `json:"catalogEntry,omitempty"`
	// Catalog is the project's state against the catalog it came from.
	Catalog   *ProjectCatalog                   `json:"catalog,omitempty"`
	Namespace string                            `json:"namespace"`
	Phase     string                            `json:"phase"`
	Message   string                            `json:"message,omitempty"`
	URL       string                            `json:"url,omitempty"`
	Digest    string                            `json:"digest,omitempty"`
	Release   int                               `json:"release"`
	Source    string                            `json:"source,omitempty"`
	Processes map[string]shpyrdv1.ProcessStatus `json:"processes,omitempty"`
	CreatedAt time.Time                         `json:"createdAt"`
	// Exposure is "external" (public LB, default) or "internal" (private LB,
	// RFC-0036). Empty means external.
	Exposure string `json:"exposure,omitempty"`
	// Access is who may open the app: public, authenticated or identified
	// (RFC-0033). Apps created before the field exist are public.
	Access string `json:"access"`
	// Maintenance is the maintenance mode (RFC-0020), only while it is on:
	// HTTP answers the page, the processes keep running.
	Maintenance *shpyrdv1.Maintenance `json:"maintenance,omitempty"`
	// Icon and IconColor are the symbol of the card on the launcher, by
	// its name, and its colour. IconURL is the image the project sent in
	// its place, and IconType its media type: an SVG is drawn as a symbol
	// in the colour, a PNG or a WebP as it is.
	Icon      string `json:"icon,omitempty"`
	IconColor string `json:"iconColor,omitempty"`
	IconURL   string `json:"iconUrl,omitempty"`
	IconType  string `json:"iconType,omitempty"`
	// Domain is the first domain of the project's own that answers: what
	// the launcher shows and opens before the address under the platform.
	Domain string `json:"domain,omitempty"`
	// Teams are the teams that have access to the project, by name; only
	// in the list.
	Teams []string `json:"teams,omitempty"`
}

func summarize(a *shpyrdv1.App) AppSummary {
	s := AppSummary{
		Exposure:     a.Spec.Exposure,
		Access:       a.EffectiveAccess(),
		ID:           a.Spec.ID,
		Slug:         project.SlugOf(a),
		DisplayName:  project.DisplayName(a),
		Description:  project.Description(a),
		CatalogEntry: a.Annotations[shpyrdv1.AnnotationCatalogEntry],
		Featured:     project.Featured(a),
		Namespace:    a.Namespace,
		Phase:        a.Status.Phase,
		Message:      a.Status.Message,
		URL:          a.Status.URL,
		Digest:       Digest(a.Status.Image),
		Processes:    a.Status.Processes,
		CreatedAt:    a.CreationTimestamp.Time,
		Icon:         project.Icon(a),
		IconColor:    project.IconColor(a),
		Domain:       domainOf(a),
	}
	s.IconURL, s.IconType = iconURL(a)
	if m := a.Spec.Maintenance; m != nil && m.Enabled {
		s.Maintenance = m
	}
	if s.Phase == "" {
		s.Phase = shpyrdv1.PhasePending
	}
	if r := a.CurrentRelease(); r != nil {
		s.Release = r.Number
	}
	if a.Spec.Source != nil {
		switch {
		case a.Spec.Source.Git != nil:
			s.Source = a.Spec.Source.Git.URL
		case a.Spec.Source.Blob != nil:
			s.Source = "archive"
		}
	}
	return s
}

// Digest returns the sha256 part of an image reference ("sha256:abcd..."
// shortened to 12 hex characters), or "" when the reference has none.
func Digest(image string) string {
	if i := strings.Index(image, "@sha256:"); i >= 0 {
		d := image[i+8:]
		if len(d) > 12 {
			d = d[:12]
		}
		return d
	}
	return ""
}

// AppDetail is the App with image references replaced by digests.
type AppDetail struct {
	ID          string `json:"id,omitempty"`
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
	Featured    bool   `json:"featured,omitempty"`
	// CatalogEntry names the catalog entry the project was installed
	// from, when it was (pkg/catalog).
	CatalogEntry string `json:"catalogEntry,omitempty"`
	// Catalog is the project's state against the catalog it came from.
	Catalog   *ProjectCatalog `json:"catalog,omitempty"`
	Icon      string          `json:"icon,omitempty"`
	IconColor string          `json:"iconColor,omitempty"`
	IconURL   string          `json:"iconUrl,omitempty"`
	IconType  string          `json:"iconType,omitempty"`
	Domain    string          `json:"domain,omitempty"`
	Namespace string          `json:"namespace"`
	// InternalHost is the project's qualified internal name (#311),
	// <slug>.<workspace>.internal; <slug>.internal is the short form from
	// inside the workspace.
	InternalHost string                            `json:"internalHost,omitempty"`
	CreatedAt    time.Time                         `json:"createdAt"`
	Spec         AppDetailSpec                     `json:"spec"`
	Status       AppDetailStatus                   `json:"status"`
	Processes    map[string]shpyrdv1.ProcessStatus `json:"processes,omitempty"`
	// GitHubFeatures: the GitHub App covers the repository, so watch paths
	// and wait for CI apply (RFC-0054). SourceNote says when they are set
	// and do not.
	GitHubFeatures bool   `json:"githubFeatures"`
	SourceNote     string `json:"sourceNote,omitempty"`
	// GitHubLinkedBy is the GitHub account whose access picked the
	// repository (RFC-0054): "Connected by …".
	GitHubLinkedBy string `json:"githubLinkedBy,omitempty"`
	// SourceWatch says how shpyrd learns of the branch's pushes.
	SourceWatch *SourceWatchView `json:"sourceWatch,omitempty"`
}

type AppDetailSpec struct {
	RedirectTo  string                      `json:"redirectTo,omitempty"`
	Source      *shpyrdv1.Source            `json:"source,omitempty"`
	PinnedImage string                      `json:"pinnedDigest,omitempty"`
	Processes   map[string]shpyrdv1.Process `json:"processes,omitempty"`
	Env         []corev1.EnvVar             `json:"env,omitempty"`
	Domains     []string                    `json:"domains,omitempty"`
	Build       *shpyrdv1.Build             `json:"build,omitempty"`
	Bindings    []shpyrdv1.Binding          `json:"bindings,omitempty"`
	Exposure    string                      `json:"exposure,omitempty"`
	Access      string                      `json:"access"`                // who may open the app (RFC-0033)
	Maintenance *shpyrdv1.Maintenance       `json:"maintenance,omitempty"` // the page in front of the app (RFC-0020)
}

type AppDetailStatus struct {
	// Transient means the platform is preparing a builder; wait rather than redeploy.
	Transient   bool                 `json:"transient,omitempty"`
	ImageUsers  []shpyrdv1.ImageUser `json:"imageUsers,omitempty"`
	Runtime     string               `json:"runtime,omitempty"`
	DefaultSize string               `json:"defaultSize,omitempty"`
	Phase       string               `json:"phase"`
	Message     string               `json:"message,omitempty"`
	Digest      string               `json:"digest,omitempty"`
	URL         string               `json:"url,omitempty"`
	LatestBuild string               `json:"latestBuild,omitempty"`
	// Generation is the spec's, ObservedGeneration the last one the
	// controller acted on: equal means the status describes this spec.
	Generation         int64              `json:"generation"`
	ObservedGeneration int64              `json:"observedGeneration"`
	Releases           []ReleaseView      `json:"releases"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	// Domains is the state of each custom domain (RFC-0034).
	Domains []shpyrdv1.DomainStatus `json:"domains,omitempty"`
	// ProcessTypes are the image's process types (RFC-0066); Release the
	// state of the release command for the release rolling out.
	ProcessTypes []string                     `json:"processTypes,omitempty"`
	Release      *shpyrdv1.ReleasePhaseStatus `json:"release,omitempty"`
	// Source is what the source watcher knows of the branch and the
	// commit pinned for it (RFC-0018).
	Source *shpyrdv1.SourceStatus `json:"source,omitempty"`
}

// ReleaseView is a release with the image reduced to its digest and linked
// to the build that produced it (when kpack still has that Build).
type ReleaseView struct {
	Number      int       `json:"number"`
	Digest      string    `json:"digest"`
	Build       int       `json:"build,omitempty"`
	Source      string    `json:"source,omitempty"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	Processes   []string  `json:"processes,omitempty"`
	// Catalog is the version of the catalog entry the release runs, when
	// it is known.
	Catalog *CatalogVersionView `json:"catalog,omitempty"`
	// Kind classifies the release: deploy, config or rollback.
	Kind string `json:"kind"`
}

// releaseKind classifies a release from what changed: a rollback by its
// note, a deploy when the build changed, otherwise a config release
// (config vars, sizes, attachments, globals).
func releaseKind(prev *shpyrdv1.Release, cur shpyrdv1.Release) string {
	switch {
	case strings.HasPrefix(cur.Description, "Rollback"):
		return "rollback"
	case prev == nil || prev.Image != cur.Image:
		return "deploy"
	default:
		return "config"
	}
}

func detail(a *shpyrdv1.App, buildByDigest map[string]int) AppDetail {
	d := AppDetail{
		ID:           a.Spec.ID,
		Slug:         project.SlugOf(a),
		DisplayName:  project.DisplayName(a),
		Description:  project.Description(a),
		Featured:     project.Featured(a),
		CatalogEntry: a.Annotations[shpyrdv1.AnnotationCatalogEntry],
		Icon:         project.Icon(a),
		IconColor:    project.IconColor(a),
		Domain:       domainOf(a),
		Namespace:    a.Namespace,
		CreatedAt:    a.CreationTimestamp.Time,
		Spec: AppDetailSpec{
			Source:      a.Spec.Source,
			PinnedImage: Digest(a.Spec.Image),
			Processes:   a.Spec.Processes,
			Env:         a.Spec.Env,
			Domains:     a.Spec.Domains,
			RedirectTo:  a.Spec.RedirectTo,
			Build:       a.Spec.Build,
			Bindings:    a.Spec.Bindings,
			Exposure:    a.Spec.Exposure,
			Access:      a.EffectiveAccess(),
			Maintenance: a.Spec.Maintenance,
		},
		Status: AppDetailStatus{
			Phase:       firstNonEmpty(a.Status.Phase, shpyrdv1.PhasePending),
			Message:     a.Status.Message,
			Digest:      Digest(a.Status.Image),
			URL:         a.Status.URL,
			LatestBuild: a.Status.LatestBuild,
			Generation:  a.Generation, ObservedGeneration: a.Status.ObservedGeneration,
			ProcessTypes: a.Status.ProcessTypes, Release: a.Status.Release,
			ImageUsers: a.Status.ImageUsers, Runtime: a.Status.Runtime, DefaultSize: a.Status.DefaultSize,
			Releases:   []ReleaseView{},
			Conditions: a.Status.Conditions,
			Domains:    a.Status.Domains,
			Source:     a.Status.Source,
		},
		Processes: a.Status.Processes,
	}
	for _, condition := range a.Status.Conditions {
		if condition.Type == shpyrdv1.ConditionBuilt && condition.Status == metav1.ConditionUnknown && condition.Reason == "PreparingBuilder" && condition.ObservedGeneration == a.Generation && a.Status.Phase != shpyrdv1.PhaseFailed {
			d.Status.Transient = true
		}
	}
	d.IconURL, d.IconType = iconURL(a)
	if a.Spec.Source != nil && a.Spec.Source.Blob != nil {
		// The blob URL is an internal address; keep only the identity.
		blob := *a.Spec.Source.Blob
		blob.URL = ""
		src := *a.Spec.Source
		src.Blob = &blob
		d.Spec.Source = &src
	}
	for i, r := range a.Status.Releases {
		dg := Digest(r.Image)
		var prev *shpyrdv1.Release
		if i > 0 {
			prev = &a.Status.Releases[i-1]
		}
		d.Status.Releases = append(d.Status.Releases, ReleaseView{
			Number: r.Number, Digest: dg, Build: buildByDigest[dg], Source: r.Source, Description: r.Description,
			CreatedAt: r.CreatedAt.Time, Processes: r.Processes, Catalog: versionView(r.Catalog), Kind: releaseKind(prev, r),
		})
	}
	return d
}

// rolloutInProgress reports whether the last requested change is still being
// rolled out; stacking another release on top only adds confusion. The way
// back is never locked behind it (#127): rollback, resize and redeploy take
// a force that cancels the rollout in progress.
func rolloutInProgress(a *shpyrdv1.App) bool {
	return a.Status.ObservedGeneration < a.Generation || a.Status.Phase == shpyrdv1.PhaseDeploying || a.Status.Phase == shpyrdv1.PhaseBuilding
}

// rolloutInProgressWords is the refusal's first sentence.
func rolloutInProgressWords(a *shpyrdv1.App) string {
	return fmt.Sprintf("a release is still rolling out (%s)", firstNonEmpty(a.Status.Message, a.Status.Phase))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) listApps(c *gin.Context) {
	var list shpyrdv1.AppList
	if err := s.apps.List(c.Request.Context(), &list); err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	// A caller whose roles cannot be read sees nothing, as with no role.
	roles, _ := s.rolesOf(c)
	type listed struct {
		name, slug string
		card       any
	}
	rows := make([]listed, 0, len(list.Items))
	ws := s.workspace(c)
	teams := s.teamsByProject(c.Request.Context(), ws)
	cat := s.catalogLookup(c.Request.Context())
	for i := range list.Items {
		a := &list.Items[i]
		if workspaceOf(a) != ws {
			continue
		}
		key := projectGrantKey(a)
		switch {
		case roles.Can(authz.ProjectView, key):
			sum := summarize(a)
			sum.Teams = teams[key]
			sum.Catalog = cat.of(a)
			rows = append(rows, listed{sum.DisplayName, sum.Slug, sum})
		case roles.Can(authz.ProjectOpen, key):
			// Who may only open the app is shown its card and nothing else.
			card := openCard(a, roles.ProjectRole(key))
			rows = append(rows, listed{card.DisplayName, card.Slug, card})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].name != rows[j].name {
			return strings.ToLower(rows[i].name) < strings.ToLower(rows[j].name)
		}
		return rows[i].slug < rows[j].slug
	})
	out := make([]any, len(rows))
	for i := range rows {
		out[i] = rows[i].card
	}
	c.JSON(http.StatusOK, out)
}

// OpenCard is a project as the launcher shows it to someone whose role only
// opens it (project.open): what the card says and where it opens, and
// nothing of how the project is built or run. It is a type of its own, so a
// field added to AppSummary does not reach it by accident.
type OpenCard struct {
	ID          string                `json:"id,omitempty"`
	Slug        string                `json:"slug"`
	DisplayName string                `json:"displayName"`
	Description string                `json:"description,omitempty"`
	Featured    bool                  `json:"featured,omitempty"`
	URL         string                `json:"url,omitempty"`
	Domain      string                `json:"domain,omitempty"`
	Exposure    string                `json:"exposure,omitempty"`
	Access      string                `json:"access"`
	Phase       string                `json:"phase"`
	Maintenance *shpyrdv1.Maintenance `json:"maintenance,omitempty"`
	// Asleep is whether a process sleeps: the card's light says so.
	Asleep    bool   `json:"asleep,omitempty"`
	Icon      string `json:"icon,omitempty"`
	IconColor string `json:"iconColor,omitempty"`
	IconURL   string `json:"iconUrl,omitempty"`
	IconType  string `json:"iconType,omitempty"`
	// Role is the person's own role on the project.
	Role string `json:"role"`
}

// openCard is the card of an app for a person whose role is role. Of the
// maintenance mode it keeps only that it is on, not its message or author.
func openCard(a *shpyrdv1.App, role string) OpenCard {
	card := OpenCard{
		ID:          a.Spec.ID,
		Slug:        project.SlugOf(a),
		DisplayName: project.DisplayName(a),
		Description: project.Description(a),
		Featured:    project.Featured(a),
		URL:         a.Status.URL,
		Domain:      domainOf(a),
		Exposure:    a.Spec.Exposure,
		Access:      a.EffectiveAccess(),
		Phase:       firstNonEmpty(a.Status.Phase, shpyrdv1.PhasePending),
		Icon:        project.Icon(a),
		IconColor:   project.IconColor(a),
		Role:        role,
	}
	card.IconURL, card.IconType = iconURL(a)
	if m := a.Spec.Maintenance; m != nil && m.Enabled {
		card.Maintenance = &shpyrdv1.Maintenance{Enabled: true}
	}
	for _, p := range a.Status.Processes {
		if p.Sleep != nil && p.Sleep.State == "sleeping" {
			card.Asleep = true
		}
	}
	return card
}

// findApp resolves a project slug within a workspace to its App (RFC-0076:
// the path carries the slug, what people type; the App is named by its id).
// A legacy project sits at app-<ws>-<slug>/<slug> and is tried first — one
// exact read; otherwise the Apps labelled with the slug are listed (from the
// cache) and the one in this workspace whose slug it is wins. ErrNotFound
// when there is none.
func (s *Server) findApp(ctx context.Context, ws, slug string) (*shpyrdv1.App, error) {
	if !project.ValidSlug(slug) {
		return nil, store.ErrNotFound
	}
	legacy := &shpyrdv1.App{}
	err := s.apps.Get(ctx, types.NamespacedName{Namespace: project.NamespaceIn(ws, slug), Name: slug}, legacy)
	if err == nil && workspaceOf(legacy) == ws {
		return legacy, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	var list shpyrdv1.AppList
	if err := s.apps.List(ctx, &list, client.MatchingLabels{shpyrdv1.LabelProject: slug}); err != nil {
		return nil, err
	}
	for i := range list.Items {
		app := &list.Items[i]
		if workspaceOf(app) == ws && project.SlugOf(app) == slug && app.DeletionTimestamp.IsZero() {
			return app, nil
		}
	}
	return nil, store.ErrNotFound
}

// projectApp is findApp for the project named in the request path, in the
// request's workspace, remembered on the request so handlers that need both
// the App and its namespace read once.
func (s *Server) projectApp(c *gin.Context) (*shpyrdv1.App, error) {
	if v, ok := c.Get("shpyrd.project"); ok {
		if app, ok := v.(*shpyrdv1.App); ok {
			return app, nil
		}
	}
	app, err := s.findApp(c.Request.Context(), s.workspace(c), c.Param("slug"))
	if err != nil {
		return nil, err
	}
	c.Set("shpyrd.project", app)
	return app, nil
}

// projectKey locates the App of the project named in the path; a zero
// key when the project does not exist (the Get that follows says so).
func (s *Server) projectKey(c *gin.Context) types.NamespacedName {
	app, err := s.projectApp(c)
	if err != nil {
		return types.NamespacedName{}
	}
	return types.NamespacedName{Namespace: app.Namespace, Name: app.Name}
}

// projectNamespace is the namespace of the project named in the path; it
// answers the request with 404 (or 502) itself when there is none.
func (s *Server) projectNamespace(c *gin.Context) (string, bool) {
	app, err := s.projectApp(c)
	if errors.Is(err, store.ErrNotFound) {
		abort(c, http.StatusNotFound, errors.New("project not found"))
		return "", false
	}
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return "", false
	}
	return app.Namespace, true
}

func (s *Server) loadApp(c *gin.Context) (*shpyrdv1.App, bool) {
	app, err := s.projectApp(c)
	if errors.Is(err, store.ErrNotFound) || apierrors.IsNotFound(err) {
		abort(c, http.StatusNotFound, errors.New("project not found"))
		return nil, false
	}
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return nil, false
	}
	// A fresh copy: handlers mutate what they load.
	return app.DeepCopy(), true
}

func (s *Server) getApp(c *gin.Context) {
	app, ok := s.loadApp(c)
	if !ok {
		return
	}
	d := s.projectDetail(c.Request.Context(), app)
	d.Catalog = s.catalogLookup(c.Request.Context()).of(app)
	c.JSON(http.StatusOK, d)
}

// CreateAppRequest creates a project: namespace app-<slug> plus the App.
// Name is the display name, any text; Slug overrides the one derived from it.
type CreateAppRequest struct {
	Exposure  string                      `json:"exposure,omitempty"`
	Name      string                      `json:"name" binding:"required"`
	Slug      string                      `json:"slug,omitempty"`
	Domains   []string                    `json:"domains,omitempty"`
	Processes map[string]shpyrdv1.Process `json:"processes,omitempty"`
	Git       *shpyrdv1.GitSource         `json:"git,omitempty"`
	SubPath   string                      `json:"subPath,omitempty"`
	// Access is who may open the app (RFC-0033); new projects start
	// authenticated unless asked to be public.
	Access string `json:"access,omitempty"`
}

func (s *Server) createApp(c *gin.Context) {
	var req CreateAppRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	app, ok := s.createProject(c, req, nil)
	if !ok {
		return
	}
	c.JSON(http.StatusCreated, summarize(app))
}

// createProject makes the project the request asks for, and answers the
// refusal itself when it cannot. decorate, when given, writes into the App
// before it is created: what a catalog entry says of a project
// (catalogInstall).
func (s *Server) createProject(c *gin.Context, req CreateAppRequest, decorate func(*shpyrdv1.App) error) (*shpyrdv1.App, bool) {
	if err := validateDeployRequest(&DeployRequest{Exposure: req.Exposure}); err != nil {
		abort(c, http.StatusBadRequest, err)
		return nil, false
	}
	req.Name = strings.TrimSpace(req.Name)
	slug := req.Slug
	if slug == "" {
		var err error
		if slug, err = project.Slug(req.Name); err != nil {
			abort(c, http.StatusBadRequest, err)
			return nil, false
		}
	} else if err := project.ValidateSlug(slug); err != nil {
		abort(c, http.StatusBadRequest, err)
		return nil, false
	}
	if project.Reserved(slug) {
		abort(c, http.StatusBadRequest, fmt.Errorf("%q is reserved for the platform; pick another name", slug))
		return nil, false
	}
	ws, err := s.tenant(c)
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return nil, false
	}
	ctx := c.Request.Context()
	if err := s.checkExposure(ctx, ws.Slug, "", req.Exposure); err != nil {
		exposureError(c, err)
		return nil, false
	}
	// The slug is unique within the workspace (RFC-0076: it is a label on
	// the App, the App is named by its id, so the API checks — not the
	// API server's name uniqueness).
	if _, err := s.findApp(ctx, ws.Slug, slug); err == nil {
		abort(c, http.StatusConflict, fmt.Errorf("project %q already exists; choose another slug, for example %s-2", slug, slug))
		return nil, false
	} else if !errors.Is(err, store.ErrNotFound) {
		abort(c, http.StatusBadGateway, err)
		return nil, false
	}
	access := req.Access
	if access == "" {
		access = shpyrdv1.AccessAuthenticated
	}
	if !validAccess(access) {
		abort(c, http.StatusBadRequest, fmt.Errorf("access must be public, authenticated or identified"))
		return nil, false
	}
	// From a GitHub repository: someone who can read it (RFC-0054).
	var linkedBy string
	if req.Git != nil && req.Git.URL != "" {
		var ok bool
		if linkedBy, ok = s.githubAccess(c, req.Git.URL); !ok {
			return nil, false
		}
	}
	// Identity (RFC-0076): a UUID, the App named by its short form in its
	// own namespace p-<short id>; the slug and workspace are labels.
	id := uuid.NewString()
	short := ids.Short(id)
	labels := project.NamespaceLabelsFor(ws.Slug, ws.ID, id, slug, short)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        project.IDNamespace(id),
		Labels:      labels,
		Annotations: map[string]string{imagescope.AnnotationRepositories: newImageRecord(ws.ID, short).Encode()},
	}}
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: short, Namespace: ns.Name, Labels: labels},
		Spec:       shpyrdv1.AppSpec{Exposure: req.Exposure, ID: id, Slug: slug, Processes: req.Processes, Access: access},
	}
	setSpecDomains(app, req.Domains)
	project.SetDisplayName(app, req.Name)
	markGitHubLinkedBy(app, linkedBy)
	if req.Git != nil && req.Git.URL != "" {
		app.Spec.Source = &shpyrdv1.Source{Git: req.Git, SubPath: req.SubPath}
	}
	if decorate != nil {
		if err := decorate(app); err != nil {
			abort(c, http.StatusBadRequest, err)
			return nil, false
		}
	}
	// The hosts it asks to serve, judged before anything is created.
	if len(app.Spec.Domains) > 0 {
		list, refusal := s.vetDomains(ctx, ws, nil, slug, nil, app.Spec.Domains)
		if refusal != nil {
			abort(c, refusal.status, refusal.err)
			return nil, false
		}
		setSpecDomains(app, list)
	}
	// One more project, with the instances its processes ask for, judged
	// against the workspace's ceilings and made under its lock.
	err = s.admit(ctx, ws.Slug, change{newProject: true, app: app, project: slug}, func(ctx context.Context) error {
		if err := s.apps.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create namespace: %w", err)
		}
		return s.apps.Create(ctx, app)
	})
	if err != nil {
		abortAdmission(c, err, http.StatusBadRequest)
		return nil, false
	}
	s.audit(c, slug, "project.create", project.Label(app), "")
	s.grantCreator(c, short) // grant key = short base36 id (RFC-0076)
	return app, true
}

// grantCreator makes a workspace member the admin of the project they
// created (RFC-0033): they may create projects but administer none
// otherwise. Platform admins administer every project already, and in
// bootstrap mode a grant would end bootstrap, so neither gets one.
func (s *Server) grantCreator(c *gin.Context, slug string) {
	roles, err := s.rolesOf(c)
	if err != nil || !roles.Enforced || roles.Can(authz.ClusterAdmin, "") {
		return
	}
	me, ok := ext.IdentityFrom(c)
	if !ok || me.Email == "" {
		return
	}
	email := strings.ToLower(me.Email)
	if _, err := s.store.AddGrant(c.Request.Context(), s.workspace(c), store.Grant{Project: slug, Role: shpyrdv1.RoleAdmin, User: email, PrincipalID: me.Subject}); err != nil && !errors.Is(err, store.ErrConflict) {
		s.log.Warn("could not grant the creator", "project", slug, "email", email, "err", err.Error())
		return
	}
	s.membershipChanged()
	s.audit(c, slug, "member.add", email, shpyrdv1.RoleAdmin+" (creator)")
}

// UpdateAppRequest changes how a project is named and shown.
type UpdateAppRequest struct {
	Name *string `json:"name,omitempty"`
	// Description is the launcher's one line under the name; Featured
	// shows the app first and larger there (RFC-0033).
	Description *string `json:"description,omitempty"`
	Featured    *bool   `json:"featured,omitempty"`
	// Icon is the symbol of the card on the launcher, by its name, and
	// IconColor its colour; "" removes either.
	Icon      *string `json:"icon,omitempty"`
	IconColor *string `json:"iconColor,omitempty"`
	// AutoDeploy switches whether a push to the project's branch deploys
	// (spec.source.git.autoDeploy, RFC-0018).
	AutoDeploy *bool `json:"autoDeploy,omitempty"`
	// WatchPaths replaces the git source's watch paths; [] removes them.
	// WaitForChecks switches wait for CI. Both need the GitHub App
	// (RFC-0054); set without it, the view's sourceNote says so.
	WatchPaths    *[]string `json:"watchPaths,omitempty"`
	WaitForChecks *bool     `json:"waitForChecks,omitempty"`
}

// updateApp changes a project's display name, description, featured flag,
// or the symbol of its card.
// Slug changes go through POST /api/projects/:slug/rename (RFC-0076 part B).
func (s *Server) updateApp(c *gin.Context) {
	var req UpdateAppRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if req.Name == nil && req.Description == nil && req.Featured == nil && req.Icon == nil && req.IconColor == nil && req.AutoDeploy == nil &&
		req.WatchPaths == nil && req.WaitForChecks == nil {
		abort(c, http.StatusBadRequest, errors.New("nothing to update: give name, description, featured, icon, iconColor, autoDeploy, watchPaths or waitForChecks"))
		return
	}
	if !cleanWatchPaths(c, &req.WatchPaths) {
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		abort(c, http.StatusBadRequest, errors.New("name must not be empty"))
		return
	}
	var changes []string
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		changes = changes[:0]
		if req.Name != nil {
			project.SetDisplayName(a, *req.Name)
			changes = append(changes, "name")
		}
		if req.Description != nil {
			project.SetDescription(a, *req.Description)
			changes = append(changes, "description")
		}
		if req.Featured != nil {
			project.SetFeatured(a, *req.Featured)
			changes = append(changes, fmt.Sprintf("featured %v", *req.Featured))
		}
		if req.Icon != nil {
			if err := project.SetIcon(a, *req.Icon); err != nil {
				return err
			}
			changes = append(changes, "icon")
		}
		if req.IconColor != nil {
			if err := project.SetIconColor(a, *req.IconColor); err != nil {
				return err
			}
			changes = append(changes, "icon colour")
		}
		if req.AutoDeploy != nil {
			if a.Spec.Source == nil || a.Spec.Source.Git == nil {
				return errors.New("the project does not deploy from a git repository: auto-deploy follows a git branch")
			}
			on := *req.AutoDeploy
			a.Spec.Source.Git.AutoDeploy = &on
			changes = append(changes, fmt.Sprintf("auto-deploy %v", on))
		}
		if req.WatchPaths != nil || req.WaitForChecks != nil {
			if a.Spec.Source == nil || a.Spec.Source.Git == nil {
				return errors.New("the project does not deploy from a git repository: watch paths and wait for CI follow a git branch")
			}
			if req.WatchPaths != nil {
				a.Spec.Source.Git.WatchPaths = *req.WatchPaths
				changes = append(changes, fmt.Sprintf("watch paths %q", *req.WatchPaths))
			}
			if req.WaitForChecks != nil {
				a.Spec.Source.Git.WaitForChecks = *req.WaitForChecks
				changes = append(changes, fmt.Sprintf("wait for CI %v", *req.WaitForChecks))
			}
		}
		return nil
	})
	if err != nil {
		return
	}
	action := "project.update"
	if req.Name != nil && req.Description == nil && req.Featured == nil && req.Icon == nil && req.IconColor == nil && req.AutoDeploy == nil && req.WatchPaths == nil && req.WaitForChecks == nil {
		action = "project.rename"
	}
	s.audit(c, project.SlugOf(app), action, project.Label(app), strings.Join(changes, ", "))
	c.JSON(http.StatusOK, s.projectDetail(c.Request.Context(), app))
}

// deployDetail summarises a deploy request for the audit trail.
func deployDetail(req DeployRequest) string {
	if req.Image != "" {
		return "image " + req.Image
	}
	if req.Git != nil {
		d := req.Git.URL + "@" + firstNonEmpty(req.Git.Revision, "main")
		if req.Strategy != "" {
			d += " (" + req.Strategy + ")"
		}
		return d
	}
	return ""
}

// DeployRequest points the app at a new source (or prebuilt image).
type DeployRequest struct {
	Git     *shpyrdv1.GitSource `json:"git,omitempty"`
	SubPath string              `json:"subPath,omitempty"`
	Image   string              `json:"image,omitempty"`
	// Blob is an archive uploaded to POST /api/sources (the CLI's local
	// deploy): the third kind of source.
	Blob *shpyrdv1.BlobSource `json:"blob,omitempty"`
	// Strategy selects "buildpacks" or "dockerfile" for source deploys;
	// empty keeps the app's current setting.
	Strategy string `json:"strategy,omitempty"`
	// Dockerfile is the path inside the directory (dockerfile strategy).
	Dockerfile string `json:"dockerfile,omitempty"`

	// What shpyrd.yaml declares travels with the deploy (RFC-0052: the CLI
	// speaks the API, the server owns the objects). A field left out keeps
	// the app's current value; Build replaces the build settings whole.
	Build     *shpyrdv1.Build             `json:"build,omitempty"`
	Processes map[string]shpyrdv1.Process `json:"processes,omitempty"`
	// Env are the plain variables shpyrd.yaml declares for every process
	// (its `env:` key); an empty list clears them, nil keeps them.
	Env      []corev1.EnvVar       `json:"env,omitempty"`
	Domains  []string              `json:"domains,omitempty"`
	Globals  *shpyrdv1.Globals     `json:"globals,omitempty"`
	Exposure string                `json:"exposure,omitempty"`
	Allow    []shpyrdv1.AllowEntry `json:"allow,omitempty"`
	// Note is the release description ("Deploy image x", a commit line).
	Note string `json:"note,omitempty"`
	// WatchPaths and WaitForChecks set the git source's (RFC-0054); left
	// out, the project's stay. The git source's own fields of those names
	// are not read: a bool cannot say "keep".
	WatchPaths    *[]string `json:"watchPaths,omitempty"`
	WaitForChecks *bool     `json:"waitForChecks,omitempty"`
}

// cleanWatchPaths cleans and checks the watch paths a request sets, and
// answers 422 with the validator's sentence when they cannot be read. It
// reports whether the request goes on. Nil is left alone.
func cleanWatchPaths(c *gin.Context, paths **[]string) bool {
	if *paths == nil {
		return true
	}
	cleaned := gitauth.CleanWatchPaths(**paths)
	if err := gitauth.ValidWatchPaths(cleaned); err != nil {
		abort(c, http.StatusUnprocessableEntity, err)
		return false
	}
	*paths = &cleaned
	return true
}

// errRepositoryChanged: the project moved to another repository between
// a deploy's access check and its write.
var errRepositoryChanged = errors.New("The project's repository changed while you deployed. Deploy again.")

func (s *Server) deployApp(c *gin.Context) {
	var req DeployRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	hasGit := req.Git != nil && req.Git.URL != ""
	hasBlob := req.Blob != nil && req.Blob.URL != ""
	if hasBlob && s.sources != nil && s.sources.ownsURL(req.Blob.URL) && !s.sources.validURL(req.Blob.URL) {
		abort(c, http.StatusBadRequest, fmt.Errorf("invalid source capability; upload the archive again"))
		return
	}
	sources := 0
	for _, has := range []bool{hasGit, hasBlob, req.Image != ""} {
		if has {
			sources++
		}
	}
	if sources == 0 {
		abort(c, http.StatusBadRequest, errors.New("provide git.url, blob or image"))
		return
	}
	if sources > 1 {
		abort(c, http.StatusBadRequest, errors.New("git, blob and image are mutually exclusive"))
		return
	}
	if err := validateDeployRequest(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if (req.WatchPaths != nil || req.WaitForChecks != nil) && !hasGit {
		abort(c, http.StatusBadRequest, errors.New("watchPaths and waitForChecks go with git"))
		return
	}
	if !cleanWatchPaths(c, &req.WatchPaths) {
		return
	}
	if req.Allow != nil {
		if err := s.validateAllow(c, c.Param("slug"), req.Allow); err != nil {
			abort(c, http.StatusBadRequest, err)
			return
		}
	}
	// Moving the project to another repository: someone who can read it
	// (RFC-0054). A redeploy of the same repository is not checked.
	var linkedBy, readURL string
	moved := false
	if hasGit {
		cur, ok := s.loadApp(c)
		if !ok {
			return
		}
		if cur.Spec.Source != nil && cur.Spec.Source.Git != nil {
			readURL = cur.Spec.Source.Git.URL
		}
		if readURL == "" || !sameRepository(readURL, req.Git.URL) {
			if linkedBy, ok = s.githubAccess(c, req.Git.URL); !ok {
				return
			}
			moved = true
		}
	}
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		switch {
		case req.Image != "":
			if refusal := s.vetImage(c.Request.Context(), a, req.Image, false); refusal != nil {
				return refusal
			}
			setSpecImage(&a.Spec, req.Image)
		case hasGit:
			if !moved {
				// Not checked, as the same repository: it must still be.
				stored := ""
				if a.Spec.Source != nil && a.Spec.Source.Git != nil {
					stored = a.Spec.Source.Git.URL
				}
				if stored == "" || !sameRepository(stored, readURL) {
					return errRepositoryChanged
				}
			}
			setSpecImage(&a.Spec, "")
			if req.Git.Revision == "" {
				req.Git.Revision = "main"
			}
			// Auto-deploy is the project's setting: a deploy that does not
			// say keeps it (RFC-0018).
			if req.Git.AutoDeploy == nil && a.Spec.Source != nil && a.Spec.Source.Git != nil {
				req.Git.AutoDeploy = a.Spec.Source.Git.AutoDeploy
			}
			// Watch paths and wait for CI are the project's settings too.
			req.Git.WatchPaths, req.Git.WaitForChecks = nil, false
			if a.Spec.Source != nil && a.Spec.Source.Git != nil {
				req.Git.WatchPaths, req.Git.WaitForChecks = a.Spec.Source.Git.WatchPaths, a.Spec.Source.Git.WaitForChecks
			}
			if req.WatchPaths != nil {
				req.Git.WatchPaths = *req.WatchPaths
			}
			if req.WaitForChecks != nil {
				req.Git.WaitForChecks = *req.WaitForChecks
			}
			a.Spec.Source = &shpyrdv1.Source{Git: req.Git, SubPath: req.SubPath}
			if moved {
				markGitHubLinkedBy(a, linkedBy)
			}
			// The source watcher reads the branch's commit again at once.
			delete(a.Annotations, shpyrdv1.AnnotationGitCommit)
			delete(a.Annotations, shpyrdv1.AnnotationGitCommitRef)
		case hasBlob:
			setSpecImage(&a.Spec, "")
			a.Spec.Source = &shpyrdv1.Source{Blob: req.Blob, SubPath: req.SubPath}
		}
		if a.Spec.Source == nil || a.Spec.Source.Git == nil {
			// No GitHub repository any more: nobody's access picked it.
			markGitHubLinkedBy(a, "")
		}
		if req.Build != nil {
			a.Spec.Build = req.Build
		}
		switch req.Strategy {
		case "":
		case shpyrdv1.StrategyBuildpacks, shpyrdv1.StrategyDockerfile:
			if a.Spec.Build == nil {
				a.Spec.Build = &shpyrdv1.Build{}
			}
			a.Spec.Build.Strategy = req.Strategy
			if req.Strategy == shpyrdv1.StrategyDockerfile && req.Dockerfile != "" {
				a.Spec.Build.Dockerfile = req.Dockerfile
			}
		}
		if req.Processes != nil {
			// Replicas of processes that already exist survive a redeclared
			// process list unless the request says otherwise.
			for name, p := range req.Processes {
				if p.Replicas == nil {
					if cur, ok := a.Spec.Processes[name]; ok {
						p.Replicas = cur.Replicas
					}
				}
				if p.Size == "" {
					if cur, ok := a.Spec.Processes[name]; ok {
						p.Size = cur.Size
					}
				}
				// Sleep and autoscale are the project's settings, not the
				// release's: shpyrd.yaml cannot declare them, so a deploy
				// keeps what the cluster has (#341). They change through
				// PATCH .../processes.
				if cur, ok := a.Spec.Processes[name]; ok {
					if p.Sleep == nil {
						p.Sleep = cur.Sleep
					}
					if p.Autoscale == nil {
						p.Autoscale = cur.Autoscale
					}
				}
				req.Processes[name] = p
			}
			a.Spec.Processes = req.Processes
		}
		if req.Env != nil {
			a.Spec.Env = req.Env
		}
		if req.Domains != nil {
			setSpecDomains(a, req.Domains)
		}
		if req.Globals != nil {
			a.Spec.Globals = req.Globals
		}
		if req.Exposure != "" {
			a.Spec.Exposure = req.Exposure
		}
		if req.Allow != nil {
			a.Spec.Allow = req.Allow
		}
		if req.Note != "" {
			if a.Annotations == nil {
				a.Annotations = map[string]string{}
			}
			a.Annotations[shpyrdv1.AnnotationReleaseNote] = req.Note
		}
		if a.Annotations == nil {
			a.Annotations = map[string]string{}
		}
		a.Annotations[configvars.AnnotationDeployRequested] = time.Now().UTC().Format(time.RFC3339Nano)
		// Who asked, for the release's outcome to be audited in their
		// name once the controller knows it (release.succeeded/failed).
		if id, ok := ext.IdentityFrom(c); ok {
			if a.Annotations == nil {
				a.Annotations = map[string]string{}
			}
			a.Annotations[shpyrdv1.AnnotationDeployedBy] = firstNonEmpty(id.Email, id.Name, id.Subject)
			a.Annotations[shpyrdv1.AnnotationDeployedSubject] = s.subjectOf(c, id)
			a.Annotations[shpyrdv1.AnnotationDeployedClient] = clientOf(id)
		}
		return nil
	})
	if err != nil {
		return
	}
	s.audit(c, project.SlugOf(app), "deploy", project.SlugOf(app), deployDetail(req))
	c.JSON(http.StatusAccepted, s.projectDetail(c.Request.Context(), app))
}

// validateAllow checks an allow list: each entry names exactly a project or
// a platform caller, and a project is one of this workspace's (not the app
// itself): allows never cross a workspace, and a name that is not there is
// a typo worth refusing now rather than a policy that admits nothing.
func (s *Server) validateAllow(c *gin.Context, self string, entries []shpyrdv1.AllowEntry) error {
	for _, e := range entries {
		if (e.Project == "" && e.Platform == "") || (e.Project != "" && e.Platform != "") {
			return fmt.Errorf("each allow entry needs exactly one of project or platform")
		}
		if e.Platform != "" && e.Platform != "actions" && e.Platform != "mcp" {
			return fmt.Errorf("platform must be actions or mcp")
		}
		if e.Project == "" {
			continue
		}
		if e.Project == self {
			return fmt.Errorf("allow: %s is this project; its own instances reach each other already", self)
		}
		if !project.ValidSlug(e.Project) {
			return fmt.Errorf("allow: %q is not a project slug", e.Project)
		}
		_, err := s.findApp(c.Request.Context(), s.workspace(c), e.Project)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("allow: no project %q in this workspace", e.Project)
		}
		if err != nil {
			return fmt.Errorf("allow: looking up %s: %w", e.Project, err)
		}
	}
	return nil
}

// validateDeployRequest checks the declared fields before anything is
// written, with shpyrd.yaml's wording since that is where they come from.
func validateDeployRequest(req *DeployRequest) error {
	switch req.Strategy {
	case "", shpyrdv1.StrategyBuildpacks, shpyrdv1.StrategyDockerfile:
	default:
		return fmt.Errorf("strategy must be buildpacks or dockerfile, got %q", req.Strategy)
	}
	if req.Build != nil {
		switch req.Build.Strategy {
		case "", shpyrdv1.StrategyBuildpacks, shpyrdv1.StrategyDockerfile:
		default:
			return fmt.Errorf("build.strategy must be buildpacks or dockerfile, got %q", req.Build.Strategy)
		}
		switch strings.ToLower(req.Build.Stack) {
		case "", "base", "full":
		default:
			return fmt.Errorf("build.stack must be base or full, got %q", req.Build.Stack)
		}
		for _, name := range req.Build.Buildpacks {
			if _, ok := controller.ResolveBuildpack(name); !ok {
				return fmt.Errorf("unknown buildpack %q in build.buildpacks; the catalog has: %s", name, strings.Join(controller.CatalogNames(), ", "))
			}
		}
		if w := req.Build.Workspace; w != "" {
			if err := validateWorkspacePath(w); err != nil {
				return err
			}
			if req.Build.Strategy == shpyrdv1.StrategyDockerfile || req.Strategy == shpyrdv1.StrategyDockerfile {
				return errors.New("build.workspace builds with buildpacks; it cannot be used with strategy: dockerfile")
			}
			if len(req.Build.Buildpacks) > 0 {
				return errors.New("build.workspace chooses its own buildpacks; remove build.buildpacks")
			}
		}
	}
	switch req.Exposure {
	case "", "external", "internal":
	default:
		return fmt.Errorf("exposure must be external or internal, got %q", req.Exposure)
	}
	for name, p := range req.Processes {
		if !processName.MatchString(name) {
			return fmt.Errorf("process %q: use lowercase letters, digits and dashes", name)
		}
		for _, m := range p.Volumes {
			if m.Name == "" || m.Path == "" {
				return fmt.Errorf("process %s: volumes need name and path", name)
			}
		}
	}
	seen := map[string]bool{}
	for _, e := range req.Env {
		if err := ValidateEnvName(e.Name); err != nil {
			return fmt.Errorf("env: %w", err)
		}
		if seen[e.Name] {
			return fmt.Errorf("env: %s is declared twice", e.Name)
		}
		seen[e.Name] = true
		if e.ValueFrom != nil {
			return fmt.Errorf("env: %s: only plain values are accepted", e.Name)
		}
	}
	return nil
}

var processName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateEnvName accepts a variable name shpyrd.yaml may declare: a POSIX
// name that is not one the platform sets on every process.
func ValidateEnvName(name string) error {
	if !envName.MatchString(name) {
		return fmt.Errorf("%q is not a variable name (letters, digits and underscores, not starting with a digit)", name)
	}
	if name == "PORT" || name == "REVISION" || strings.HasPrefix(name, "SHPYRD_") {
		return fmt.Errorf("%s is set by the platform and cannot be declared", name)
	}
	return nil
}

// deleteApp removes the app namespace, which cascades to everything in it.
func (s *Server) deleteApp(c *gin.Context) {
	app, ok := s.loadApp(c)
	if !ok {
		return
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: app.Namespace}}
	if err := s.apps.Delete(c.Request.Context(), ns); err != nil && !apierrors.IsNotFound(err) {
		abort(c, http.StatusBadGateway, err)
		return
	}
	// Grants on a destroyed project go with it (RFC-0033).
	if err := s.store.DeleteProjectGrants(c.Request.Context(), s.workspace(c), projectGrantKey(app)); err != nil {
		s.log.Warn("could not remove the project's grants", "project", project.SlugOf(app), "err", err.Error())
	} else {
		s.membershipChanged()
	}
	s.audit(c, project.SlugOf(app), "project.destroy", project.SlugOf(app), "")
	c.JSON(http.StatusAccepted, gin.H{"status": "deleting"})
}

type scaleRequest struct {
	Process  string `json:"process" binding:"required"`
	Replicas *int32 `json:"replicas" binding:"required"`
}

func (s *Server) scaleApp(c *gin.Context) {
	var req scaleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if *req.Replicas < 0 || *req.Replicas > maxReplicas {
		abort(c, http.StatusBadRequest, fmt.Errorf("replicas must be between 0 and %d", maxReplicas))
		return
	}
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		if a.Spec.Processes == nil {
			a.Spec.Processes = map[string]shpyrdv1.Process{"web": {}}
		}
		if _, ok := a.Spec.Processes[req.Process]; !ok && req.Process != "web" {
			return fmt.Errorf("unknown process %q", req.Process)
		}
		// On a process that follows its load the count is its minimum.
		return s.setReplicas(c.Request.Context(), a, req.Process, *req.Replicas)
	})
	if err != nil {
		return
	}
	s.audit(c, project.SlugOf(app), "scale", project.SlugOf(app), fmt.Sprintf("%s=%d", req.Process, *req.Replicas))
	c.JSON(http.StatusOK, summarize(app))
}

type rollbackRequest struct {
	Release int `json:"release" binding:"required"`
	// Force rolls back while a release is still rolling out (#127): the
	// rollout in progress is cancelled by it.
	Force bool `json:"force,omitempty"`
}

func (s *Server) rollbackApp(c *gin.Context) {
	var req rollbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		target := a.ReleaseByNumber(req.Release)
		if target == nil {
			return fmt.Errorf("release v%d not found", req.Release)
		}
		if cur := a.CurrentRelease(); cur != nil && cur.Number == target.Number {
			return fmt.Errorf("v%d is the current release", req.Release)
		}
		if !req.Force && rolloutInProgress(a) {
			return fmt.Errorf("%s; wait for it to finish, or roll back anyway with force (the rollout in progress is cancelled)", rolloutInProgressWords(a))
		}
		if refusal := s.vetImage(c.Request.Context(), a, target.Image, true); refusal != nil {
			return refusal
		}
		// Pin the build and sizes; the controller restores the config vars snapshot.
		setSpecImage(&a.Spec, target.Image)
		restoreSizes(a, target)
		a.Spec.Bindings = append([]shpyrdv1.Binding(nil), target.Bindings...)
		if a.Annotations == nil {
			a.Annotations = map[string]string{}
		}
		a.Annotations[shpyrdv1.AnnotationReleaseNote] = fmt.Sprintf("Rollback to v%d", req.Release)
		a.Annotations[shpyrdv1.AnnotationRollbackTo] = fmt.Sprint(req.Release)
		return nil
	})
	if err != nil {
		return
	}
	s.audit(c, project.SlugOf(app), "rollback", project.SlugOf(app), fmt.Sprintf("to v%d", req.Release)+forcedNote(req.Force))
	c.JSON(http.StatusOK, summarize(app))
}

// redeployRequest chooses what a redeploy does; empty lets the server
// decide from the project's state.
type redeployRequest struct {
	// Action is "restart" (new instances of the current release) or
	// "rebuild" (build the same source again).
	Action string `json:"action"`
}

// RedeployResult says what the redeploy did.
type RedeployResult struct {
	Action  string     `json:"action"`
	Message string     `json:"message"`
	App     AppSummary `json:"app"`
}

// redeployApp restarts the current release, or builds the same source again
// when the last build failed (or when asked): the button for "try it again"
// that creates no release.
// exposureRequest changes how a project is exposed (RFC-0036).
type exposureRequest struct {
	Exposure string `json:"exposure" binding:"required"`
}

func (s *Server) setExposure(c *gin.Context) {
	var req exposureRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if req.Exposure != "external" && req.Exposure != "internal" {
		abort(c, http.StatusBadRequest, fmt.Errorf("exposure must be external or internal"))
		return
	}
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		a.Spec.Exposure = req.Exposure
		return nil
	})
	if err != nil {
		return
	}
	s.audit(c, project.SlugOf(app), "exposure", project.SlugOf(app), req.Exposure)
	c.JSON(http.StatusOK, summarize(app))
}

func validAccess(a string) bool {
	return a == shpyrdv1.AccessPublic || a == shpyrdv1.AccessAuthenticated || a == shpyrdv1.AccessIdentified
}

// accessRequest changes who may open the app (RFC-0033).
type accessRequest struct {
	Access string `json:"access" binding:"required"`
}

func (s *Server) setAccess(c *gin.Context) {
	var req accessRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if !validAccess(req.Access) {
		abort(c, http.StatusBadRequest, fmt.Errorf("access must be public, authenticated or identified"))
		return
	}
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		a.Spec.Access = req.Access
		return nil
	})
	if err != nil {
		return
	}
	s.audit(c, project.SlugOf(app), "access", project.SlugOf(app), req.Access)
	c.JSON(http.StatusOK, summarize(app))
}

func (s *Server) redeployApp(c *gin.Context) {
	var req redeployRequest
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			abort(c, http.StatusBadRequest, err)
			return
		}
	}
	if req.Action != "" && req.Action != "restart" && req.Action != "rebuild" {
		abort(c, http.StatusBadRequest, fmt.Errorf("action must be restart or rebuild"))
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	action := req.Action
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		buildFailed := a.HasSource() && a.Spec.Image == "" && meta.IsStatusConditionFalse(a.Status.Conditions, shpyrdv1.ConditionBuilt)
		if action == "" {
			action = "restart"
			if buildFailed {
				action = "rebuild"
			}
		}
		if action == "rebuild" && (!a.HasSource() || a.Spec.Image != "") {
			return fmt.Errorf("nothing to build: the project runs a pinned image")
		}
		releaseFailed := a.Status.Release != nil && a.Status.Release.State == shpyrdv1.ReleaseFailed
		if action == "restart" && a.CurrentRelease() == nil && !releaseFailed {
			return fmt.Errorf("nothing to restart: no release yet")
		}
		if action == "restart" && a.Status.Phase == shpyrdv1.PhaseBuilding {
			return fmt.Errorf("a build is running; wait for it to finish")
		}
		if a.Annotations == nil {
			a.Annotations = map[string]string{}
		}
		if action == "rebuild" {
			a.Annotations[shpyrdv1.AnnotationRebuildAt] = now
		} else {
			a.Annotations[shpyrdv1.AnnotationRestartedAt] = now
		}
		return nil
	})
	if err != nil {
		return
	}
	msg := "Restarting the instances of the current release"
	if cur := app.CurrentRelease(); cur != nil && action == "restart" {
		msg = fmt.Sprintf("Restarting the instances of v%d", cur.Number)
	}
	if action == "restart" && app.Status.Release != nil && app.Status.Release.State == shpyrdv1.ReleaseFailed {
		// The release command failed before anything rolled out: the
		// retry is the command itself (RFC-0066).
		msg = "Running the release command again"
	}
	if action == "rebuild" {
		msg = "Building the same source again"
	}
	s.audit(c, project.SlugOf(app), "redeploy", project.SlugOf(app), action)
	c.JSON(http.StatusOK, RedeployResult{Action: action, Message: msg, App: summarize(app)})
}

// restoreSizes puts back the instance sizes a release ran with.
func restoreSizes(a *shpyrdv1.App, rel *shpyrdv1.Release) {
	if len(rel.Sizes) == 0 {
		return
	}
	if a.Spec.Processes == nil {
		a.Spec.Processes = map[string]shpyrdv1.Process{}
	}
	for proc, size := range rel.Sizes {
		p, ok := a.Spec.Processes[proc]
		if !ok && proc != "web" {
			continue
		}
		if size != "custom" {
			p.Size = size
			p.Resources = corev1.ResourceRequirements{}
		}
		a.Spec.Processes[proc] = p
	}
}

// mutateApp applies a read-modify-write with conflict retries and writes the
// HTTP error itself; callers only check err != nil.
func (s *Server) mutateApp(c *gin.Context, mutate func(*shpyrdv1.App) error) (*shpyrdv1.App, error) {
	// The project named in the path, in the request's workspace: an
	// unknown one is a 404 here, not an empty name handed to Kubernetes
	// ("resource name may not be empty").
	found, err := s.projectApp(c)
	if errors.Is(err, store.ErrNotFound) || apierrors.IsNotFound(err) {
		abort(c, http.StatusNotFound, errors.New("project not found"))
		return nil, err
	}
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return nil, err
	}
	key := types.NamespacedName{Namespace: found.Namespace, Name: found.Name}
	for attempt := 0; attempt < 5; attempt++ {
		app := &shpyrdv1.App{}
		if err := s.apps.Get(c.Request.Context(), key, app); err != nil {
			if apierrors.IsNotFound(err) {
				abort(c, http.StatusNotFound, errors.New("project not found"))
			} else {
				abort(c, http.StatusBadGateway, err)
			}
			return nil, err
		}
		if app.Annotations[shpyrdv1.AnnotationMaintenance] != "" {
			err := errors.New("project maintenance is in progress")
			abort(c, http.StatusLocked, err)
			return nil, err
		}
		beforeExposure := app.Spec.Exposure
		beforeDomains := slices.Clone(app.Spec.Domains)
		beforeImage := app.Spec.Image
		if err := mutate(app); err != nil {
			status := http.StatusBadRequest
			var refusal *imageRefusal
			if errors.As(err, &refusal) {
				status = refusal.status
			}
			if strings.Contains(err.Error(), "rolling out") || errors.Is(err, errRepositoryChanged) {
				status = http.StatusConflict
			}
			abort(c, status, err)
			return nil, err
		}
		if err := s.vetAppDomains(c, app, beforeDomains); err != nil {
			return nil, err
		}
		if err := s.vetAppImage(c, app, beforeImage); err != nil {
			return nil, err
		}
		if err := s.checkExposure(c.Request.Context(), s.workspace(c), beforeExposure, app.Spec.Exposure); err != nil {
			exposureError(c, err)
			return nil, err
		}
		// The workspace's plan (RFC-0033): judged on the App as it would
		// be stored, whatever the change was, and written under the
		// workspace's lock.
		err := s.admit(c.Request.Context(), s.workspace(c), change{app: app, project: app.Spec.Slug}, func(ctx context.Context) error {
			return s.apps.Update(ctx, app)
		})
		if err == nil {
			return app, nil
		}
		if apierrors.IsConflict(err) {
			continue
		}
		abortAdmission(c, err, http.StatusBadRequest)
		return nil, err
	}
	err = errors.New("too many conflicts")
	abort(c, http.StatusConflict, err)
	return nil, err
}

// listAllow is GET /api/projects/:slug/allow: who may reach this project
// from inside the cluster.
func (s *Server) listAllow(c *gin.Context) {
	app, ok := s.loadApp(c)
	if !ok {
		return
	}
	allow := app.EffectiveAllow()
	if allow == nil {
		allow = []shpyrdv1.AllowEntry{}
	}
	c.JSON(http.StatusOK, allow)
}

// setAllow is PUT /api/projects/:slug/allow: replace the allow list.
func (s *Server) setAllow(c *gin.Context) {
	var req []shpyrdv1.AllowEntry
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if err := s.validateAllow(c, c.Param("slug"), req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	app, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		a.Spec.Allow = req
		return nil
	})
	if err != nil {
		return
	}
	s.audit(c, project.SlugOf(app), "allow", project.SlugOf(app), fmt.Sprintf("%d entries", len(req)))
	c.JSON(http.StatusOK, app.EffectiveAllow())
}

// RenameAppRequest asks to change the project's slug (RFC-0076 part B).
type RenameAppRequest struct {
	Slug string  `json:"slug"`
	Name *string `json:"name,omitempty"`
}

// renameApp is POST /api/projects/:slug/rename. For an ID-named project it
// changes spec.slug + display labels + moves the old host; for a legacy project
// it is refused — the project must be migrated first.
func (s *Server) renameApp(c *gin.Context) {
	var req RenameAppRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	newSlug := strings.TrimSpace(req.Slug)
	if err := project.ValidateSlug(newSlug); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	if project.Reserved(newSlug) {
		abort(c, http.StatusBadRequest, fmt.Errorf("%q is reserved; pick another slug", newSlug))
		return
	}
	app, ok := s.loadApp(c)
	if !ok {
		return
	}
	if !project.IDNamed(app) {
		abort(c, http.StatusBadRequest, fmt.Errorf("project %q uses legacy naming; run `shpyrd projects migrate %s` first", project.SlugOf(app), project.SlugOf(app)))
		return
	}
	oldSlug := project.SlugOf(app)
	if newSlug == oldSlug {
		c.JSON(http.StatusOK, detail(app, nil))
		return
	}
	ws := s.workspace(c)
	// Slug must be free in the workspace.
	if _, err := s.findApp(c.Request.Context(), ws, newSlug); err == nil {
		abort(c, http.StatusConflict, fmt.Errorf("project %q already exists in this workspace", newSlug))
		return
	}
	// Build the current default host to store in the redirect annotation:
	// the app's address in its workspace (RFC-0033 names).
	wsObj, _ := s.store.Workspace(c.Request.Context(), ws)
	oldHost := ""
	if wsObj != nil {
		oldHost = s.appHostsIn(c.Request.Context(), wsObj, project.SlugOf(app))[0]
	}
	if _, err := s.mutateApp(c, func(a *shpyrdv1.App) error {
		a.Spec.Slug = newSlug
		a.Labels[shpyrdv1.LabelProject] = newSlug
		// Record the old host so the controller creates the 301 redirect.
		if oldHost != "" {
			type movedHost struct {
				Host string    `json:"host"`
				At   time.Time `json:"at"`
			}
			entry, _ := json.Marshal([]movedHost{{Host: oldHost, At: time.Now().UTC()}})
			if a.Annotations == nil {
				a.Annotations = map[string]string{}
			}
			a.Annotations[shpyrdv1.AnnotationMovedHosts] = string(entry)
		}
		if req.Name != nil {
			project.SetDisplayName(a, *req.Name)
		}
		return nil
	}); err != nil {
		return
	}
	// Rekey grants and the store's slug.
	ctx := c.Request.Context()
	if err := s.store.RenameProjectSlug(ctx, ws, oldSlug, newSlug); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("rename: could not rekey grants", "err", err)
	}
	s.audit(c, newSlug, "project.rename", oldSlug+" → "+newSlug, "")
	// Load the fresh app by ID (not slug — the slug just changed).
	fresh := &shpyrdv1.App{}
	if err := s.apps.Get(c.Request.Context(), types.NamespacedName{Namespace: app.Namespace, Name: app.Name}, fresh); err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, detail(fresh, nil))
}

// validateWorkspacePath accepts a package's path inside the source, as
// the CLI writes it: relative, slash-separated, every segment a name.
func validateWorkspacePath(p string) error {
	bad := strings.HasPrefix(p, "/") || strings.Contains(p, `\`)
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." {
			bad = true
		}
	}
	if bad {
		return fmt.Errorf("build.workspace must be a package's path inside the source, like apps/web; got %q", p)
	}
	return nil
}
