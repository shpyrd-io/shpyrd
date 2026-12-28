package backup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// RFC-0037: the export carries the install record, cluster objects, every
// project's objects and state Secrets, and the source archives; the age
// round trip needs the passphrase.
func TestExportEncryptReadRoundTrip(t *testing.T) {
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sources/abc123.tgz" {
			_, _ = w.Write([]byte("tarball"))
			return
		}
		http.NotFound(w, r)
	}))
	defer src.Close()

	kube := kubefake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop", Labels: map[string]string{"shpyrd.io/project": "shop"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "shpyrd-install", Namespace: "shpyrd-system"}, Data: map[string]string{"profile": "oci"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shpyrd-global-env", Namespace: "shpyrd-system"}, Data: map[string][]byte{"TZ": []byte("UTC")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shop-env", Namespace: "app-shop", Labels: map[string]string{"shpyrd.io/app": "shop"}, UID: "u1", ResourceVersion: "9"}, Data: map[string][]byte{"GREETING": []byte("hi")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shop-release-v1", Namespace: "app-shop", Labels: map[string]string{"app.kubernetes.io/managed-by": "shpyrd", "shpyrd.io/app": "shop", "shpyrd.io/release": "1"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "db-app", Namespace: "app-shop", Labels: map[string]string{"app.kubernetes.io/managed-by": "cloudnative-pg"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shpyrd-registry", Namespace: "app-shop", Labels: map[string]string{"app.kubernetes.io/managed-by": "shpyrd"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "db-backups-object-storage", Namespace: "app-shop", Labels: map[string]string{"app.kubernetes.io/managed-by": "shpyrd"}}},
	)
	scheme := runtime.NewScheme()
	app := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "shpyrd.io/v1alpha1", "kind": "App",
		"metadata": map[string]interface{}{"name": "shop", "namespace": "app-shop", "uid": "x", "resourceVersion": "3", "ownerReferences": []interface{}{map[string]interface{}{"kind": "X"}}},
		"spec":     map[string]interface{}{"source": map[string]interface{}{"blob": map[string]interface{}{"sha256": "abc123", "url": "http://shpyrd-server.shpyrd-system.svc/api/sources/abc123.tgz"}}},
		"status":   map[string]interface{}{"phase": "Running"},
	}}
	team := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "shpyrd.io/v1alpha1", "kind": "Team",
		"metadata": map[string]interface{}{"name": "platform"},
		"spec":     map[string]interface{}{"members": []interface{}{"ops@example.test"}},
	}}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "apps"}:           "AppList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "volumes"}:        "VolumeList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "postgres"}:       "PostgresList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "redis"}:          "RedisList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "logdrains"}:      "LogDrainList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "teams"}:          "TeamList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "projectmembers"}: "ProjectMemberList",
		{Group: "dex.coreos.com", Version: "v1", Resource: "passwords"}:       "PasswordList",
		{Group: "dex.coreos.com", Version: "v1", Resource: "connectors"}:      "ConnectorList",
	}, app, team)

	st := store.NewMemory()
	if _, err := st.TouchIdentity(context.Background(), store.DefaultWorkspace, store.Identity{Email: "ops@example.test", Issuer: "https://idp.test", Subject: "ops"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.PutTeam(context.Background(), store.DefaultWorkspace, store.Team{Name: "platform", Members: []string{"ops@example.test"}}); err != nil {
		t.Fatal(err)
	}
	e := &Exporter{Kube: kube, Dynamic: dyn, SystemNamespace: "shpyrd-system", SourceBase: src.URL, Cluster: "dev", Profile: "oci", Version: "v0.3.4", Store: st}
	var plain bytes.Buffer
	man, err := e.Export(context.Background(), &plain)
	if err != nil {
		t.Fatal(err)
	}
	if man.Sources != 1 || len(man.Projects) != 1 || man.Projects[0] != "shop" || man.Objects < 5 {
		t.Errorf("manifest = %+v", man)
	}

	// Encrypt, fail with the wrong passphrase, succeed with the right one.
	var enc bytes.Buffer
	w, err := Encrypt(&enc, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(w, bytes.NewReader(plain.Bytes()))
	_ = w.Close()
	if _, err := Decrypt(bytes.NewReader(enc.Bytes()), "wrong"); err == nil {
		t.Error("wrong passphrase must fail")
	}
	dec, err := Decrypt(bytes.NewReader(enc.Bytes()), "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	a, err := Read(dec)
	if err != nil {
		t.Fatal(err)
	}
	if a.Manifest.Cluster != "dev" || string(a.Files["sources/abc123.tgz"]) != "tarball" {
		t.Errorf("archive = %+v", a.Manifest)
	}
	apps, err := a.Objects("projects/app-shop/apps.yaml")
	if err != nil || len(apps) != 1 {
		t.Fatalf("apps: %v %d", err, len(apps))
	}
	if _, has := apps[0].Object["status"]; has {
		t.Error("status must be stripped")
	}
	if apps[0].GetUID() != "" || apps[0].GetResourceVersion() != "" || len(apps[0].GetOwnerReferences()) != 0 {
		t.Error("identity fields must be stripped")
	}
	secrets, _ := a.Objects("projects/app-shop/secrets.yaml")
	names := map[string]bool{}
	for _, s := range secrets {
		names[s.GetName()] = true
	}
	if !names["shop-env"] || names["shop-release-v1"] || names["db-app"] || names["shpyrd-registry"] || names["db-backups-object-storage"] {
		t.Errorf("secrets kept = %v", names)
	}
	var dump store.Dump
	if err := json.Unmarshal(a.Files["cluster/store.json"], &dump); err != nil || len(dump.Teams) != 2 || dump.Teams[1].Name != "platform" {
		t.Errorf("store dump: %v %+v", err, dump)
	}
	if _, has := a.Files["system/configmap-shpyrd-install.yaml"]; !has {
		t.Error("install record missing")
	}
	if len(a.Paths("projects/app-shop/")) < 3 {
		t.Errorf("project files = %v", a.Paths("projects/app-shop/"))
	}
}

func TestParseURI(t *testing.T) {
	b, p, err := ParseURI("s3://my-bucket/platform/dev")
	if err != nil || b != "my-bucket" || p != "platform/dev" {
		t.Errorf("%s %s %v", b, p, err)
	}
	if _, _, err := ParseURI("https://x"); err == nil {
		t.Error("scheme must be s3")
	}
}

// Restore into an empty cluster creates the project's objects in
// dependency order and uploads the sources; a second run skips the project.
func TestRestore(t *testing.T) {
	a := &Archive{Manifest: Manifest{Projects: []string{"shop"}}, Files: map[string][]byte{
		"system/configmap-shpyrd-install.yaml": []byte("---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: shpyrd-install, namespace: shpyrd-system}\ndata:\n  profile: oci\n  vars: |\n    SHPYRD_DOMAIN: oci.example.test\n"),
		"system/secret-shpyrd-global-env.yaml": []byte("---\napiVersion: v1\nkind: Secret\nmetadata: {name: shpyrd-global-env, namespace: shpyrd-system}\ndata: {TZ: VVRD}\n"),
		"cluster/teams.yaml":                   []byte("---\napiVersion: shpyrd.io/v1alpha1\nkind: Team\nmetadata: {name: platform}\nspec: {members: [ops@example.test]}\n"),
		"projects/app-shop/namespace.yaml":     []byte("---\napiVersion: v1\nkind: Namespace\nmetadata: {name: app-shop, labels: {shpyrd.io/project: shop}}\n"),
		"projects/app-shop/secrets.yaml":       []byte("---\napiVersion: v1\nkind: Secret\nmetadata: {name: shop-env, namespace: app-shop}\ndata: {A: Yg==}\n"),
		"projects/app-shop/postgres.yaml":      []byte("---\napiVersion: shpyrd.io/v1alpha1\nkind: Postgres\nmetadata: {name: db, namespace: app-shop}\nspec: {size: small}\n"),
		"projects/app-shop/apps.yaml":          []byte("---\napiVersion: shpyrd.io/v1alpha1\nkind: App\nmetadata: {name: shop, namespace: app-shop}\nspec: {source: {blob: {sha256: abc123}}}\n"),
		"sources/abc123.tgz":                   []byte("tarball"),
		// An explicit workspace's dump (RFC-0033): its row and its teams.
		"cluster/workspaces/acme.json": []byte(`{"version":1,"workspace":{"slug":"acme","name":"Acme","address":"acme.example.test","status":"active"},"teams":[{"name":"owners","members":["ana@acme.test"],"platformRole":"platform-admin"}]}`),
	}}
	profile, vars := a.InstallRecord()
	if profile != "oci" || vars["SHPYRD_DOMAIN"] != "oci.example.test" {
		t.Errorf("install record: %s %v", profile, vars)
	}
	if got := a.ProjectNamespaces(); len(got) != 1 || got[0] != "app-shop" {
		t.Errorf("namespaces = %v", got)
	}

	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
	var order []string
	uploaded := map[string]int{}
	imported := &store.Dump{}
	byWorkspace := map[string]*store.Dump{}
	r := &Restorer{Dynamic: dyn, Archive: a, System: true,
		UploadSourceURL: func(_ context.Context, sha string, data []byte) (string, error) {
			uploaded[sha] += len(data)
			return "http://new-cluster/api/sources/" + sha + ".tgz?token=new-capability", nil
		},
		ImportStore: func(_ context.Context, ws string, d *store.Dump, _, _ bool) error {
			if ws == "" {
				imported = d
			} else {
				byWorkspace[ws] = d
			}
			return nil
		},
		Log: func(f string, args ...any) { order = append(order, fmt.Sprintf(f, args...)) }}
	res, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 6 || res.Sources != 1 || uploaded["abc123"] != 7 || len(res.Projects) != 1 {
		t.Errorf("result = %+v uploaded=%v", res, uploaded)
	}
	restored, err := dyn.Resource(schema.GroupVersionResource{Group: "shpyrd.io", Version: "v1alpha1", Resource: "apps"}).Namespace("app-shop").Get(context.Background(), "shop", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	restoredURL, _, _ := unstructured.NestedString(restored.Object, "spec", "source", "blob", "url")
	if restoredURL != "http://new-cluster/api/sources/abc123.tgz?token=new-capability" {
		t.Errorf("restore kept old source URL: %q", restoredURL)
	}
	// An archive from before the store carries Team objects: they become a dump.
	if len(imported.Teams) != 1 || imported.Teams[0].Name != "platform" || len(imported.Teams[0].Members) != 1 {
		t.Errorf("imported = %+v", imported)
	}
	// The explicit workspace's dump goes to its own workspace, row included.
	if d := byWorkspace["acme"]; d == nil || d.Workspace.Slug != "acme" || d.Workspace.Address != "acme.example.test" || len(d.Teams) != 1 {
		t.Errorf("acme dump = %+v", d)
	}
	if res.Created != 6 {
		t.Errorf("a workspace dump is not a cluster object to apply: created = %d", res.Created)
	}
	joined := strings.Join(order, "\n")
	if strings.Index(joined, "postgres app-shop/db") > strings.Index(joined, "app app-shop/shop") {
		t.Errorf("postgres must come before the app:\n%s", joined)
	}
	if strings.Contains(joined, "shpyrd-install") {
		t.Error("the install record must not be applied")
	}
	// The project namespace exists now: the whole project is skipped.
	res2, err := (&Restorer{Dynamic: dyn, Archive: a}).Run(context.Background())
	if err != nil || len(res2.SkippedProjects) != 1 || res2.Created != 0 {
		t.Errorf("second run = %+v %v", res2, err)
	}
	// --overwrite updates in place.
	res3, err := (&Restorer{Dynamic: dyn, Archive: a, Overwrite: true}).Run(context.Background())
	if err != nil || res3.Updated != 3 {
		t.Errorf("overwrite run = %+v %v", res3, err)
	}
	// An unknown project is an error naming what the archive has.
	if _, err := (&Restorer{Dynamic: dyn, Archive: a, Projects: []string{"nope"}}).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "shop") {
		t.Errorf("unknown project: %v", err)
	}
}

// The daily job buffered the whole archive and died at its memory limit
// (#119): the encrypted archive now goes to a file, ready to upload with its
// size known, and a source streams into it when the server says how long it
// is; one sent without a length is still read whole. An export that fails
// leaves no file behind.
func TestExportEncryptedSpoolsToDiskAndStreamsSources(t *testing.T) {
	big := strings.Repeat("source bytes ", 4096)
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sources/sized.tgz":
			w.Header().Set("Content-Length", fmt.Sprint(len(big)))
			_, _ = w.Write([]byte(big))
		case "/api/sources/chunked.tgz":
			w.(http.Flusher).Flush() // no length: chunked
			_, _ = w.Write([]byte("short"))
		case "/api/sources/broken.tgz":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer src.Close()
	at := map[string]string{} // where an app's source is, when not here
	exporter := func(shas ...string) *Exporter {
		kube := kubefake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop", Labels: map[string]string{"shpyrd.io/project": "shop"}}})
		var apps []runtime.Object
		for _, sha := range shas {
			apps = append(apps, &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "shpyrd.io/v1alpha1", "kind": "App",
				"metadata": map[string]interface{}{"name": sha, "namespace": "app-shop"},
				"spec":     map[string]interface{}{"source": map[string]interface{}{"blob": map[string]interface{}{"sha256": sha, "url": cmp.Or(at[sha], src.URL) + "/api/sources/" + sha + ".tgz"}}},
			}})
		}
		dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "apps"}:      "AppList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "volumes"}:   "VolumeList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "postgres"}:  "PostgresList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "redis"}:     "RedisList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "logdrains"}: "LogDrainList",
			{Group: "dex.coreos.com", Version: "v1", Resource: "passwords"}:  "PasswordList",
			{Group: "dex.coreos.com", Version: "v1", Resource: "connectors"}: "ConnectorList",
		}, apps...)
		return &Exporter{Kube: kube, Dynamic: dyn, SystemNamespace: "shpyrd-system", SourceBase: src.URL, Cluster: "dev"}
	}

	dir := t.TempDir()
	f, man, err := exporter("sized", "chunked").ExportEncrypted(context.Background(), dir, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if man.Sources != 2 {
		t.Errorf("manifest = %+v", man)
	}
	if !strings.HasPrefix(filepath.Base(f.Name()), "platform-backup-") || !strings.HasSuffix(f.Name(), ".tar.gz.age") || filepath.Dir(f.Name()) != dir {
		t.Errorf("file = %s", f.Name())
	}
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		t.Fatalf("stat: %v %+v", err, info)
	}
	// Open at the start: what the upload reads is the whole file.
	data, err := io.ReadAll(f)
	if err != nil || int64(len(data)) != info.Size() {
		t.Fatalf("read %d of %d bytes: %v", len(data), info.Size(), err)
	}
	dec, err := Decrypt(bytes.NewReader(data), "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	a, err := Read(dec)
	if err != nil {
		t.Fatal(err)
	}
	if string(a.Files["sources/sized.tgz"]) != big || string(a.Files["sources/chunked.tgz"]) != "short" || a.Manifest.Cluster != "dev" {
		t.Errorf("sources: sized=%d chunked=%q cluster=%s", len(a.Files["sources/sized.tgz"]), a.Files["sources/chunked.tgz"], a.Manifest.Cluster)
	}

	// One project's source that is gone, or was never here, does not cost
	// the others their backup.
	at["elsewhere"] = "https://builds.example.test"
	if man, err := exporter("sized", "missing", "elsewhere").Export(context.Background(), io.Discard); err != nil || man.Sources != 1 || strings.Join(man.MissingSources, " ") != "missing" {
		t.Errorf("a source is gone: %+v %v", man, err)
	}
	if man, err := exporter("elsewhere").Export(context.Background(), io.Discard); err != nil || len(man.MissingSources) != 0 {
		t.Errorf("a source elsewhere: %+v %v", man, err)
	}
	// One archive, and it is gone: a small install still has its backup.
	if man, err := exporter("missing").Export(context.Background(), io.Discard); err != nil || strings.Join(man.MissingSources, " ") != "missing" {
		t.Errorf("the only source is gone: %+v %v", man, err)
	}

	// A store that has none of them, or that fails, ends the export, and the
	// half-written file is removed.
	failed := t.TempDir()
	for what, shas := range map[string][]string{"none of the 2": {"missing", "missing-too"}, "broken: 500": {"sized", "broken"}} {
		if _, _, err := exporter(shas...).ExportEncrypted(context.Background(), failed, "correct horse"); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if left, _ := os.ReadDir(failed); len(left) != 0 {
		t.Errorf("files left after a failed export: %v", left)
	}
}

// A digest that cannot be part of an address is never asked of the source
// server: it is listed as missing when the archive is the platform's, and
// whether the export succeeds depends on the other archives only.
func TestExportSkipsADigestThatCannotBePartOfAnAddress(t *testing.T) {
	var asked []string
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		switch r.URL.Path {
		case "/api/sources/saved.tgz":
			_, _ = w.Write([]byte("tarball"))
		case "/api/sources/broken.tgz":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer src.Close()
	at := map[string]string{} // where an app's source is, when not here
	exporter := func(shas ...string) *Exporter {
		kube := kubefake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop", Labels: map[string]string{"shpyrd.io/project": "shop"}}})
		var apps []runtime.Object
		for i, sha := range shas {
			apps = append(apps, &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "shpyrd.io/v1alpha1", "kind": "App",
				"metadata": map[string]interface{}{"name": fmt.Sprint("app", i), "namespace": "app-shop"},
				"spec":     map[string]interface{}{"source": map[string]interface{}{"blob": map[string]interface{}{"sha256": sha, "url": cmp.Or(at[sha], src.URL) + "/api/sources/x.tgz"}}},
			}})
		}
		dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "apps"}:      "AppList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "volumes"}:   "VolumeList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "postgres"}:  "PostgresList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "redis"}:     "RedisList",
			{Group: "shpyrd.io", Version: "v1alpha1", Resource: "logdrains"}: "LogDrainList",
			{Group: "dex.coreos.com", Version: "v1", Resource: "passwords"}:  "PasswordList",
			{Group: "dex.coreos.com", Version: "v1", Resource: "connectors"}: "ConnectorList",
		}, apps...)
		return &Exporter{Kube: kube, Dynamic: dyn, SystemNamespace: "shpyrd-system", SourceBase: src.URL, Cluster: "dev"}
	}

	for _, bad := range []string{"%zz", "ab\x7fcd", "ab\ncd"} {
		asked = nil
		var buf bytes.Buffer
		man, err := exporter("saved", bad, "gone").Export(context.Background(), &buf)
		if err != nil {
			t.Fatalf("%q: %v", bad, err)
		}
		if man.Sources != 1 || len(man.MissingSources) != 2 || man.MissingSources[0] != min(bad, "gone") || man.MissingSources[1] != max(bad, "gone") {
			t.Errorf("%q: manifest = %+v", bad, man)
		}
		slices.Sort(asked)
		if got := strings.Join(asked, " "); got != "/api/sources/gone.tgz /api/sources/saved.tgz" {
			t.Errorf("%q: asked %q", bad, got)
		}
		a, err := Read(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if got := a.Paths("sources/"); len(got) != 1 || got[0] != "sources/saved.tgz" {
			t.Errorf("%q: sources = %v", bad, got)
		}
		// The app is in the backup as it is in the cluster.
		apps, err := a.Objects("projects/app-shop/apps.yaml")
		if err != nil || len(apps) != 3 {
			t.Fatalf("%q: apps: %v %d", bad, err, len(apps))
		}
		var shas []string
		for _, app := range apps {
			sha, _, _ := unstructured.NestedString(app.Object, "spec", "source", "blob", "sha256")
			shas = append(shas, sha)
		}
		if !slices.Contains(shas, bad) {
			t.Errorf("%q: apps hold %q", bad, shas)
		}

		// The only source of the install, and next to one that is gone.
		for _, shas := range [][]string{{bad}, {bad, "gone"}} {
			if man, err := exporter(shas...).Export(context.Background(), io.Discard); err != nil || man.Sources != 0 || len(man.MissingSources) != len(shas) {
				t.Errorf("%q: %v: %+v %v", bad, shas, man, err)
			}
		}
		// It neither saves nor fails an export the others decide.
		for what, shas := range map[string][]string{"none of the 2": {bad, "gone", "gone-too"}, "broken: 500": {bad, "broken"}} {
			if _, err := exporter(shas...).Export(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), what) {
				t.Errorf("%q: %s: %v", bad, what, err)
			}
		}

		at[bad] = "https://builds.example.test"
		if man, err := exporter("saved", bad).Export(context.Background(), io.Discard); err != nil || man.Sources != 1 || len(man.MissingSources) != 0 {
			t.Errorf("%q elsewhere: %+v %v", bad, man, err)
		}
		delete(at, bad)
	}

	// An address of the source server that is wrong by itself ends the export.
	e := exporter("saved")
	e.SourceBase = "http://%zz"
	if _, err := e.Export(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "source server address") {
		t.Errorf("a wrong server address: %v", err)
	}
}
