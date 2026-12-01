package api

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/ids"
	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// A project runs, from the platform registry, only images of its own
// repositories and of the shared ones, on every path through the API that
// writes or runs an image.

const (
	scopeHost = "10.96.0.50:5000"
	scopeSum  = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	scopeSum2 = "@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func scopeFixture(t *testing.T, image string, releases ...func(own string) shpyrdv1.Release) (*Server, client.Client, string) {
	t.Helper()
	app := &shpyrdv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop", Annotations: map[string]string{shpyrdv1.AnnotationDisplayName: "Shop"}},
		Spec:       shpyrdv1.AppSpec{Image: image},
		Status:     shpyrdv1.AppStatus{Image: image},
	}
	s, cr := newTestServer(t, nil, []client.Object{app})
	ws, err := s.store.Workspace(context.Background(), store.DefaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	own := scopeHost + "/" + imagescope.ImagePath(ids.Short(ws.ID), "shop")
	if len(releases) > 0 {
		cur := &shpyrdv1.App{}
		if err := cr.Get(context.Background(), client.ObjectKeyFromObject(app), cur); err != nil {
			t.Fatal(err)
		}
		for _, r := range releases {
			cur.Status.Releases = append(cur.Status.Releases, r(own))
		}
		if err := cr.Status().Update(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
	}
	return s, cr, own
}

func scopeSpecImage(t *testing.T, cr client.Client) string {
	t.Helper()
	got := &shpyrdv1.App{}
	if err := cr.Get(context.Background(), types.NamespacedName{Namespace: "app-shop", Name: "shop"}, got); err != nil {
		t.Fatal(err)
	}
	return got.Spec.Image
}

func TestCreatedProjectHasItsRepositoriesRecorded(t *testing.T) {
	s, cr := newTestServer(t, nil, nil)
	rec := do(t, s, "POST", "/api/projects", `{"name":"Plain"}`, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var apps shpyrdv1.AppList
	if err := cr.List(context.Background(), &apps); err != nil || len(apps.Items) != 1 {
		t.Fatalf("apps = %d (%v)", len(apps.Items), err)
	}
	app := &apps.Items[0]
	ns := &corev1.Namespace{}
	if err := cr.Get(context.Background(), types.NamespacedName{Name: app.Namespace}, ns); err != nil {
		t.Fatal(err)
	}
	ws, err := s.store.Workspace(context.Background(), store.DefaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	want := imagescope.NewRecord(ids.Short(ws.ID), app.Name)
	got, err := imagescope.Decode(ns.Annotations[imagescope.AnnotationRepositories])
	if err != nil || got != want {
		t.Fatalf("record = %+v (%v), want %+v", got, err, want)
	}
}

func TestDeployRefusesAnImageOutsideTheProjectsRepositories(t *testing.T) {
	s, cr, own := scopeFixture(t, "ghcr.io/acme/shop:1")
	for _, image := range []string{
		scopeHost + "/apps/otherkey/other" + scopeSum,
		scopeHost + "/apps/otherkey/other:v2",
		strings.ToUpper(scopeHost) + "/apps/otherkey/other:v2" + scopeSum,
		own + "x" + scopeSum,
		scopeHost + "/apps/../apps/otherkey/other",
	} {
		rec := do(t, s, "POST", "/api/projects/shop/deploy", `{"image":"`+image+`"}`, true)
		if rec.Code < 400 || rec.Code > 499 {
			t.Errorf("%s: %d %s", image, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "only images of its own repository") || strings.Contains(body, "otherkey") {
			t.Errorf("%s: the sentence is %s", image, body)
		}
		if got := scopeSpecImage(t, cr); got != "ghcr.io/acme/shop:1" {
			t.Errorf("%s: the App changed to %q", image, got)
		}
	}
	for _, image := range []string{
		own + scopeSum, own + ":v1", own + "/builder:b1", "quay.io/acme/shop:1" + scopeSum, scopeHost + "/shpyrd/builder" + scopeSum,
	} {
		if rec := do(t, s, "POST", "/api/projects/shop/deploy", `{"image":"`+image+`"}`, true); rec.Code != http.StatusAccepted {
			t.Errorf("%s: %d %s", image, rec.Code, rec.Body.String())
		}
		if got := scopeSpecImage(t, cr); got != image {
			t.Errorf("spec.image = %q, want %q", got, image)
		}
	}
}

func TestDeployJudgesAnImageTheAppAlreadyHolds(t *testing.T) {
	held := scopeHost + "/apps/otherkey/other" + scopeSum
	s, _, _ := scopeFixture(t, held)
	if rec := do(t, s, "POST", "/api/projects/shop/deploy", `{"image":"`+held+`"}`, true); rec.Code < 400 || rec.Code > 499 {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestRollbackRefusesAReleaseOutsideTheProjectsRepositories(t *testing.T) {
	s, cr, own := scopeFixture(t, "",
		func(string) shpyrdv1.Release {
			return shpyrdv1.Release{Number: 1, Image: scopeHost + "/apps/otherkey/other" + scopeSum}
		},
		func(string) shpyrdv1.Release { return shpyrdv1.Release{Number: 2, Image: "ghcr.io/acme/shop:2"} },
		func(own string) shpyrdv1.Release { return shpyrdv1.Release{Number: 3, Image: own + scopeSum2} },
		func(string) shpyrdv1.Release { return shpyrdv1.Release{Number: 4, Image: "ghcr.io/acme/shop:4"} },
	)
	rec := do(t, s, "POST", "/api/projects/shop/rollback", `{"release":1}`, true)
	if rec.Code < 400 || rec.Code > 499 || !strings.Contains(rec.Body.String(), "this project's repository") || strings.Contains(rec.Body.String(), "otherkey") {
		t.Fatalf("rollback to a foreign release: %d %s", rec.Code, rec.Body.String())
	}
	got := &shpyrdv1.App{}
	if err := cr.Get(context.Background(), types.NamespacedName{Namespace: "app-shop", Name: "shop"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Image != "" || got.Annotations[shpyrdv1.AnnotationRollbackTo] != "" {
		t.Errorf("the App changed: image %q annotations %v", got.Spec.Image, got.Annotations)
	}
	for n, want := range map[int]string{2: "ghcr.io/acme/shop:2", 3: own + scopeSum2} {
		if rec := do(t, s, "POST", "/api/projects/shop/rollback", `{"release":`+string(rune('0'+n))+`}`, true); rec.Code != http.StatusOK {
			t.Errorf("rollback to v%d: %d %s", n, rec.Code, rec.Body.String())
		}
		if got := scopeSpecImage(t, cr); got != want {
			t.Errorf("rollback to v%d: image %q, want %q", n, got, want)
		}
	}
}

func TestRunCreatesNoPodForAnImageOutsideTheProjectsRepositories(t *testing.T) {
	s, cr, own := scopeFixture(t, scopeHost+"/apps/otherkey/other"+scopeSum)
	rec := do(t, s, "POST", "/api/projects/shop/run", `{"command":["true"],"detach":true}`, true)
	if rec.Code < 400 || rec.Code > 499 || !strings.Contains(rec.Body.String(), "only images of its own repository") {
		t.Fatalf("run: %d %s", rec.Code, rec.Body.String())
	}
	pods, err := s.kube.Kube.CoreV1().Pods("app-shop").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(pods.Items) != 0 {
		t.Fatalf("pods = %d (%v)", len(pods.Items), err)
	}

	cur := &shpyrdv1.App{}
	if err := cr.Get(context.Background(), types.NamespacedName{Namespace: "app-shop", Name: "shop"}, cur); err != nil {
		t.Fatal(err)
	}
	cur.Spec.Image = own + scopeSum
	if err := cr.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, s, "POST", "/api/projects/shop/run", `{"command":["true"],"detach":true}`, true); rec.Code != http.StatusCreated {
		t.Errorf("run of an own image: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRestoredProjectRunsOnlyImagesOfItsOwnRepositories(t *testing.T) {
	s, cr, own := scopeFixture(t, "")
	app := &shpyrdv1.App{}
	if err := cr.Get(context.Background(), types.NamespacedName{Namespace: "app-shop", Name: "shop"}, app); err != nil {
		t.Fatal(err)
	}
	foreign := scopeHost + "/apps/otherkey/other" + scopeSum
	m := &projectArchiveMetadata{}
	m.Spec.Image = foreign
	m.Status.Image = foreign
	if err := s.applyArchiveConfiguration(context.Background(), app, m, true, nil); err == nil {
		t.Fatal("an archive that records another project's image was applied")
	}
	if got := scopeSpecImage(t, cr); got != "" {
		t.Errorf("spec.image = %q", got)
	}
	m.Status.Image = own + scopeSum
	if err := s.applyArchiveConfiguration(context.Background(), app, m, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := scopeSpecImage(t, cr); got != own+scopeSum {
		t.Errorf("spec.image = %q", got)
	}
	// What the archive's spec records is not taken when the status has no image.
	m.Status.Image = ""
	if err := s.applyArchiveConfiguration(context.Background(), app, m, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := scopeSpecImage(t, cr); got != "" {
		t.Errorf("spec.image = %q", got)
	}
}

func TestRecoveredProjectRunsNoImageOutsideItsRepositories(t *testing.T) {
	const shared = scopeHost + "/shpyrd/builder" + scopeSum
	const elsewhere = "ghcr.io/example/shop" + scopeSum
	s, cr, own := scopeFixture(t, "")
	app := &shpyrdv1.App{}
	if err := cr.Get(context.Background(), types.NamespacedName{Namespace: "app-shop", Name: "shop"}, app); err != nil {
		t.Fatal(err)
	}
	foreign := scopeHost + "/apps/otherkey/other" + scopeSum
	apply := func(specImage, statusImage string) error {
		m := &projectArchiveMetadata{}
		m.Spec.Image = specImage
		m.Status.Image = statusImage
		return s.applyArchiveConfiguration(context.Background(), app, m, false, nil)
	}
	for name, c := range map[string][2]string{
		"in the status":    {"", foreign},
		"in the spec only": {foreign, ""},
		"in both":          {foreign, foreign},
	} {
		if err := apply(c[0], c[1]); err == nil {
			t.Errorf("recovery %s: an image of another project was brought back", name)
		}
		if got := scopeSpecImage(t, cr); got != "" {
			t.Errorf("recovery %s: spec.image = %q", name, got)
		}
	}
	for _, image := range []string{own + scopeSum, shared, elsewhere} {
		if err := apply(image, ""); err != nil {
			t.Errorf("recovery of %s: %v", image, err)
		}
		if got := scopeSpecImage(t, cr); got != image {
			t.Errorf("recovery of %s: spec.image = %q", image, got)
		}
		if err := apply("", image); err != nil {
			t.Errorf("recovery of %s from the status: %v", image, err)
		}
	}
}

// Only the funnel (image_scope.go) assigns spec.image to something other
// than the empty string; the judgement is in mutateApp, deploy, rollback,
// run and restore.
func TestSpecImageAssignedOnlyByTheFunnel(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		if file == "image_scope.go" {
			continue
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if assignsSpecImage(lhs) && !(len(n.Lhs) == len(n.Rhs) && emptyString(n.Rhs[i])) {
						t.Errorf("%s: spec.image is assigned outside the funnel: use setSpecImage", fset.Position(lhs.Pos()))
					}
				}
			case *ast.CompositeLit:
				if isAppSpec(n.Type) {
					for _, el := range n.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Image" {
								t.Errorf("%s: an AppSpec is built with an Image outside the funnel", fset.Position(kv.Pos()))
							}
						}
					}
				}
			}
			return true
		})
	}
	if checked < 50 {
		t.Fatalf("only %d files read: the guard is not looking at pkg/api", checked)
	}
}

// assignsSpecImage says an assignment target is the Image of an App's spec:
// <x>.Spec.Image, or a variable named spec.
func assignsSpecImage(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Image" {
		return false
	}
	switch x := sel.X.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "Spec"
	case *ast.Ident:
		return x.Name == "spec"
	}
	return false
}

func emptyString(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && (lit.Value == `""` || lit.Value == "``")
}

func TestSpecImageGuardRecognisesAssignments(t *testing.T) {
	for src, want := range map[string]bool{
		"a.Spec.Image = x":                 true,
		"spec.Image = x":                   true,
		`a.Spec.Image = ""`:                false,
		"app.Status.Image = x":             false,
		"pod.Spec.Containers[0].Image = x": false,
		"c.Image = x":                      false,
	} {
		stmt, err := parser.ParseExpr("func(){ " + src + " }")
		if err != nil {
			t.Fatal(err)
		}
		got := false
		ast.Inspect(stmt, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok {
				for i, lhs := range as.Lhs {
					got = got || assignsSpecImage(lhs) && !emptyString(as.Rhs[i])
				}
			}
			return true
		})
		if got != want {
			t.Errorf("%q: flagged = %v, want %v", src, got, want)
		}
	}
}
