package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/install"
	"github.com/shpyrd-io/shpyrd/pkg/kube"
	"github.com/shpyrd-io/shpyrd/pkg/objectstore"
	"github.com/shpyrd-io/shpyrd/pkg/project"
	"github.com/shpyrd-io/shpyrd/pkg/projectarchive"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// A restored bucket serves the files of another bucket only when the
// platform finds that bucket in a project of the same workspace that the
// person restoring administers.

func scopeNamespace(name, workspace, slug string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: project.NamespaceLabels(workspace, slug), Annotations: map[string]string{imagescope.AnnotationRepositories: imagescope.NewRecord(workspace, slug).Encode()}}}
}

func scopeApp(namespace, slug string) *shpyrdv1.App {
	return &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: slug, Namespace: namespace, Annotations: map[string]string{}}, Spec: shpyrdv1.AppSpec{Slug: slug}, Status: shpyrdv1.AppStatus{Phase: shpyrdv1.PhasePending}}
}

func scopeBucket(namespace, name, slug string) *shpyrdv1.ObjectBucket {
	return &shpyrdv1.ObjectBucket{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{shpyrdv1.LabelProject: slug}}}
}

// bucketScopeObjects are the project "copy", which the restores go into,
// and buckets of every kind around it.
func bucketScopeObjects() []client.Object {
	backups := scopeBucket("app-shop", "db-backups", "shop")
	backups.Labels = map[string]string{shpyrdv1.LabelBucketPostgres: "db"}
	owned := scopeBucket("app-shop", "owned-backups", "shop")
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: shpyrdv1.GroupVersion.String(), Kind: "Postgres", Name: "owned", UID: "u"}}
	platform := scopeBucket("app-shop", "dumps", "")
	platform.Labels = nil
	leaving := scopeBucket("app-shop", "leaving", "shop")
	leaving.Finalizers = []string{"shpyrd.io/object-bucket"}
	now := metav1.Now()
	leaving.DeletionTimestamp = &now
	// An App of another workspace whose labels say it is of this one: the
	// namespace is what counts.
	posing := scopeApp("app-posing", "posing")
	posing.Labels = map[string]string{shpyrdv1.LabelWorkspace: store.DefaultWorkspace}
	// Labelled as of this workspace now, recorded in another; and one with
	// no record.
	relabelled := scopeNamespace("app-relabelled", "other", "relabelled")
	relabelled.Labels[shpyrdv1.LabelWorkspace] = store.DefaultWorkspace
	unrecorded := scopeNamespace("app-unrecorded", store.DefaultWorkspace, "unrecorded")
	unrecorded.Annotations = nil
	return []client.Object{
		relabelled, scopeApp("app-relabelled", "relabelled"), scopeBucket("app-relabelled", "uploads", "relabelled"),
		unrecorded, scopeApp("app-unrecorded", "unrecorded"), scopeBucket("app-unrecorded", "uploads", "unrecorded"),
		scopeNamespace("app-copy", store.DefaultWorkspace, "copy"), scopeApp("app-copy", "copy"),
		scopeNamespace("app-shop", store.DefaultWorkspace, "shop"), scopeApp("app-shop", "shop"),
		scopeBucket("app-shop", "uploads", "shop"), backups, owned, platform, leaving,
		scopeNamespace("app-other", "other", "site"), scopeApp("app-other", "site"), scopeBucket("app-other", "uploads", "site"),
		scopeNamespace("app-posing", "other", "posing"), posing, scopeBucket("app-posing", "uploads", "posing"),
	}
}

func bucketScopeServer(t *testing.T) (*Server, client.Client) {
	t.Helper()
	s, cr := newTestServer(t, nil, bucketScopeObjects())
	onGateway(s)
	return s, cr
}

func onGateway(s *Server) {
	vars := s.opts.Vars
	s.opts.Vars = func(key string) string {
		if key == install.VarGatewayBucket {
			return "shpyrd-objects"
		}
		if vars == nil {
			return ""
		}
		return vars(key)
	}
}

// bucketArchive is an uploaded archive with those buckets and no files.
func bucketArchive(t *testing.T, buckets ...archivedBucket) string {
	t.Helper()
	b, err := projectarchive.New(t.TempDir(), projectarchive.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	raw, _ := json.Marshal(projectArchiveMetadata{Name: "shop", Config: map[string][]byte{}, Buckets: buckets})
	if err := b.Add(t.Context(), "project.json", bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := b.Write(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// untouched fails when the refused restore paused the project, left an
// operation or made a bucket.
func untouched(t *testing.T, cr client.Client, what string) {
	t.Helper()
	app := &shpyrdv1.App{}
	if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "copy"}, app); err != nil {
		t.Fatal(err)
	}
	if app.Annotations[shpyrdv1.AnnotationMaintenance] != "" {
		t.Errorf("%s: the project was paused", what)
	}
	if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: projectOperationSecret}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("%s: an operation was recorded: %v", what, err)
	}
	var made shpyrdv1.ObjectBucketList
	if err := cr.List(t.Context(), &made, client.InNamespace("app-copy")); err != nil || len(made.Items) != 0 {
		t.Errorf("%s: buckets made: %d, %v", what, len(made.Items), err)
	}
}

func TestRestoreRefusesABucketThatIsNotTheWorkspaces(t *testing.T) {
	s, cr := bucketScopeServer(t)
	answer := ""
	for what, logical := range map[string]string{
		"another workspace's":                 objectstore.LogicalBucketName("app-other", "uploads"),
		"another workspace's, by its App":     objectstore.LogicalBucketName("app-posing", "uploads"),
		"another workspace's, relabelled":     objectstore.LogicalBucketName("app-relabelled", "uploads"),
		"a project's without a record":        objectstore.LogicalBucketName("app-unrecorded", "uploads"),
		"a database's backups":                objectstore.LogicalBucketName("app-shop", "db-backups"),
		"a database's backups, by its owner":  objectstore.LogicalBucketName("app-shop", "owned-backups"),
		"the platform's":                      objectstore.LogicalBucketName("app-shop", "dumps"),
		"one being deleted":                   objectstore.LogicalBucketName("app-shop", "leaving"),
		"one that does not exist":             objectstore.LogicalBucketName("app-shop", "nothing"),
		"not a logical name":                  "platform-backups",
		"the platform's name for the project": "shpyrd-app-shop-uploads",
	} {
		rec := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t, archivedBucket{Name: "uploads", Logical: logical}), true)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s: %d %s", what, rec.Code, rec.Body.String())
		}
		// One answer for all: it does not say whether the bucket exists.
		if answer == "" {
			answer = rec.Body.String()
		}
		if rec.Body.String() != answer {
			t.Errorf("%s: the answer differs: %s, want %s", what, rec.Body.String(), answer)
		}
		untouched(t, cr, what)
	}
	if !strings.Contains(answer, "exported with files") {
		t.Errorf("the answer does not say what to do: %s", answer)
	}
	// One bucket out of place refuses the whole archive.
	rec := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t,
		archivedBucket{Name: "good", Logical: objectstore.LogicalBucketName("app-shop", "uploads")},
		archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-other", "uploads")}), true)
	if rec.Code != http.StatusConflict {
		t.Errorf("a good bucket and another workspace's: %d %s", rec.Code, rec.Body.String())
	}
	untouched(t, cr, "a good bucket and another workspace's")
}

// A refusal is in the audit log, and its reason only in the server's.
func TestARefusedRestoreIsAuditedAndLogged(t *testing.T) {
	s, _ := bucketScopeServer(t)
	entries := githubAudits(t)
	var logged bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&logged, nil))
	rec := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-other", "uploads")}), true)
	const reason = "of another workspace"
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), reason) || !strings.Contains(logged.String(), reason) {
		t.Errorf("%d %s, logged %s", rec.Code, rec.Body.String(), logged.String())
	}
	found := false
	for _, e := range *entries {
		if e.Action == "project.restore.refused" {
			found = true
			if strings.Contains(e.Detail, reason) {
				t.Errorf("the audit log says why: %s", e.Detail)
			}
		}
	}
	if !found {
		t.Errorf("no refusal in the audit log: %+v", *entries)
	}
}

// The platform's bucket in the project is not restored as one of its own,
// whether or not the archive carries files for it.
func TestRestoreRefusesThePlatformsBucketInTheProject(t *testing.T) {
	for _, archived := range []archivedBucket{
		{Name: "db-backups", Logical: objectstore.LogicalBucketName("app-shop", "db-backups")},
		{Name: "owned-backups"}, {Name: "dumps", Files: true},
	} {
		s, cr := bucketScopeServer(t)
		c, rec := scopeContext()
		if s.vetArchiveBuckets(c, scopeApp("app-shop", "shop"), &projectArchiveMetadata{Buckets: []archivedBucket{archived}}) || rec.Code != http.StatusConflict {
			t.Errorf("%s: %d %s", archived.Name, rec.Code, rec.Body.String())
		}
		untouched(t, cr, archived.Name)
	}
}

// Without the files a person may still choose to have the rest back: an
// empty bucket of the same name, made first, is kept.
func TestRestoreKeepsTheBucketMadeInPlaceOfOneThatIsGone(t *testing.T) {
	s, cr := bucketScopeServer(t)
	if err := cr.Create(t.Context(), scopeBucket("app-copy", "uploads", "copy")); err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-gone", "uploads")}), true)
	b := &shpyrdv1.ObjectBucket{}
	if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "uploads"}, b); rec.Code != http.StatusOK || err != nil || b.Spec.Alias != "" {
		t.Errorf("%d %s, alias %q, %v", rec.Code, rec.Body.String(), b.Spec.Alias, err)
	}
}

// The operator's route follows the same rule.
func TestClusterRestoreRefusesABucketOfAnotherWorkspace(t *testing.T) {
	s, cr := bucketScopeServer(t)
	archive := bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-other", "uploads")})
	rec := do(t, s, "POST", "/api/cluster/project-archives/"+archiveProjectID(scopeApp("app-copy", "copy"))+"/restore", archive, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	untouched(t, cr, "the operator's restore")
}

func TestRestoreServesABucketOnlyToWhoAdministersItsProject(t *testing.T) {
	s, cr := bucketScopeServer(t)
	logical := objectstore.LogicalBucketName("app-shop", "uploads")
	archive := bucketArchive(t, archivedBucket{Name: "uploads", Logical: logical})
	unknown := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-shop", "nothing")}), true)

	sid, csrf, _ := signInPerson(t, s, "ana@example.test", store.WorkspaceRoleMember)
	grant := func(key, role string) {
		t.Helper()
		if _, err := s.store.AddGrant(t.Context(), store.DefaultWorkspace, store.Grant{Project: key, Role: role, User: "ana@example.test"}); err != nil {
			t.Fatal(err)
		}
		s.authz.Invalidate()
	}
	restore := func() *httptest.ResponseRecorder {
		return doCookie(t, s, "POST", "/api/project-archives/copy/restore", archive, sid, csrf)
	}
	grant("copy", shpyrdv1.RoleAdmin)
	if rec := restore(); rec.Code != http.StatusConflict || rec.Body.String() != unknown.Body.String() {
		t.Fatalf("no role on the bucket's project: %d %s", rec.Code, rec.Body.String())
	}
	untouched(t, cr, "no role on the bucket's project")
	grant("shop", shpyrdv1.RoleDeveloper)
	if rec := restore(); rec.Code != http.StatusConflict {
		t.Fatalf("a developer of the bucket's project: %d %s", rec.Code, rec.Body.String())
	}
	untouched(t, cr, "a developer of the bucket's project")
	grant("shop", shpyrdv1.RoleAdmin)
	if rec := restore(); rec.Code != http.StatusOK {
		t.Fatalf("an admin of both projects: %d %s", rec.Code, rec.Body.String())
	}
	b := &shpyrdv1.ObjectBucket{}
	if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "uploads"}, b); err != nil || b.Spec.Alias != logical {
		t.Errorf("the restored bucket serves %q, %v; want %q", b.Spec.Alias, err, logical)
	}
}

// A namespace whose App is gone has nobody who administers it but those who
// administer every project.
func TestRestoreOfABucketWithoutAnApp(t *testing.T) {
	s, cr := bucketScopeServer(t)
	if err := cr.Delete(t.Context(), &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Namespace: "app-shop", Name: "shop"}}); err != nil {
		t.Fatal(err)
	}
	archive := bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-shop", "uploads")})
	sid, csrf, _ := signInPerson(t, s, "ana@example.test", store.WorkspaceRoleMember)
	for _, project := range []string{"copy", "shop"} {
		if _, err := s.store.AddGrant(t.Context(), store.DefaultWorkspace, store.Grant{Project: project, Role: shpyrdv1.RoleAdmin, User: "ana@example.test"}); err != nil {
			t.Fatal(err)
		}
	}
	s.authz.Invalidate()
	if rec := doCookie(t, s, "POST", "/api/project-archives/copy/restore", archive, sid, csrf); rec.Code != http.StatusConflict {
		t.Fatalf("a project's admin: %d %s", rec.Code, rec.Body.String())
	}
	untouched(t, cr, "a project's admin")
	if rec := do(t, s, "POST", "/api/project-archives/copy/restore", archive, true); rec.Code != http.StatusOK {
		t.Errorf("the operator: %d %s", rec.Code, rec.Body.String())
	}
}

// A project's own bucket needs nobody else's: it is made again under its
// own name, or kept when it is still there.
func TestRestoreOfTheProjectsOwnBucketNeedsNoAlias(t *testing.T) {
	for what, logical := range map[string]string{
		"in the gateway":            objectstore.LogicalBucketName("app-copy", "uploads"),
		"from before the gateway":   "shpyrd-app-copy-uploads",
		"no name, as never serving": "",
	} {
		s, cr := bucketScopeServer(t)
		archive := bucketArchive(t, archivedBucket{Name: "uploads", Logical: logical})
		for _, step := range []string{"gone", "still there"} {
			if rec := do(t, s, "POST", "/api/project-archives/copy/restore", archive, true); rec.Code != http.StatusOK {
				t.Fatalf("%s, %s: %d %s", what, step, rec.Code, rec.Body.String())
			}
			b := &shpyrdv1.ObjectBucket{}
			if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "uploads"}, b); err != nil || b.Spec.Alias != "" {
				t.Errorf("%s, %s: alias %q, %v", what, step, b.Spec.Alias, err)
			}
		}
	}
}

// A bucket a restore made serves another's files and has none: an archive
// that names it leads to the first one, which is judged as well.
func TestRestoreFollowsABucketThatServesAnothers(t *testing.T) {
	first := objectstore.LogicalBucketName("app-shop", "uploads")
	for what, c := range map[string]struct {
		alias string
		want  int
	}{
		"of this workspace":   {first, http.StatusOK},
		"of another":          {objectstore.LogicalBucketName("app-other", "uploads"), http.StatusConflict},
		"one that serves too": {objectstore.LogicalBucketName("app-shop", "second"), http.StatusConflict},
	} {
		second, third := scopeBucket("app-shop", "second", "shop"), scopeBucket("app-shop", "third", "shop")
		second.Spec.Alias, third.Spec.Alias = first, c.alias
		s, cr := newTestServer(t, nil, append(bucketScopeObjects(), second, third))
		onGateway(s)
		rec := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-shop", "third")}), true)
		if rec.Code != c.want {
			t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
		}
		if c.want != http.StatusOK {
			untouched(t, cr, what)
			continue
		}
		b := &shpyrdv1.ObjectBucket{}
		if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "uploads"}, b); err != nil || b.Spec.Alias != first {
			t.Errorf("%s: alias %q, %v", what, b.Spec.Alias, err)
		}
		// Its own export says where the files are.
		app := &shpyrdv1.App{}
		if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-shop", Name: "shop"}, app); err != nil {
			t.Fatal(err)
		}
		m, err := s.projectArchiveMetadata(t.Context(), app)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range m.Buckets {
			if b.Name == "third" && b.Logical != first {
				t.Errorf("exported as %q, want %q", b.Logical, first)
			}
		}
	}
}

func scopeContext() (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/", nil)
	return c, rec
}

// An archive that carries the files needs no other bucket, whatever it
// names; and no alias is written that was not judged.
func TestAliasIsWrittenOnlyWhenJudged(t *testing.T) {
	s, cr := bucketScopeServer(t)
	app := scopeApp("app-copy", "copy")
	if err := cr.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: projectOperationSecret, Namespace: "app-copy", Labels: map[string]string{projectOperationLabel: "op"}}}); err != nil {
		t.Fatal(err)
	}
	op := &projectArchiveOperation{ID: "op", Kind: "restore"}
	foreign := objectstore.LogicalBucketName("app-other", "uploads")

	carried := &projectArchiveMetadata{Buckets: []archivedBucket{{Name: "carried", Logical: foreign, Files: true}}}
	if c, rec := scopeContext(); !s.vetArchiveBuckets(c, app, carried) {
		t.Fatalf("an archive with its files: %s", rec.Body.String())
	}
	if err := s.createArchiveResources(t.Context(), app, op, carried); err != nil {
		t.Fatal(err)
	}
	b := &shpyrdv1.ObjectBucket{}
	if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "carried"}, b); err != nil || b.Spec.Alias != "" {
		t.Errorf("an archive with its files: alias %q, %v", b.Spec.Alias, err)
	}

	for what, logical := range map[string]string{"another workspace's": foreign, "one that would be accepted": objectstore.LogicalBucketName("app-shop", "uploads")} {
		m := &projectArchiveMetadata{Buckets: []archivedBucket{{Name: "unjudged", Logical: logical}}}
		if err := s.createArchiveResources(t.Context(), app, op, m); err == nil {
			t.Errorf("%s: written without being judged", what)
		}
		if err := cr.Get(t.Context(), types.NamespacedName{Namespace: "app-copy", Name: "unjudged"}, b); !apierrors.IsNotFound(err) {
			t.Errorf("%s: the bucket was made: %v", what, err)
		}
	}
	// What was judged is not read from the archive.
	var m projectArchiveMetadata
	if err := json.Unmarshal([]byte(`{"aliases":{"x":"x"},"Aliases":{"x":"x"}}`), &m); err != nil || m.aliases != nil {
		t.Errorf("aliases from an archive = %v, %v", m.aliases, err)
	}
}

// Not knowing whose a bucket is refuses the restore.
func TestRestoreRefusesWhenTheBucketsCannotBeRead(t *testing.T) {
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	cr := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(bucketScopeObjects()...).WithStatusSubresource(&shpyrdv1.App{}).
		WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			// Every bucket of the cluster: the lookup by logical name.
			if _, ok := list.(*shpyrdv1.ObjectBucketList); ok && len(opts) == 0 {
				return errors.New("the API server is away")
			}
			return w.List(ctx, list, opts...)
		}}).Build()
	s, _ := newTestServerOn(t, store.NewMemory(), cr, nil, nil)
	onGateway(s)
	rec := do(t, s, "POST", "/api/project-archives/copy/restore", bucketArchive(t, archivedBucket{Name: "uploads", Logical: objectstore.LogicalBucketName("app-shop", "uploads")}), true)
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "away") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	untouched(t, cr, "a lookup that failed")
}
