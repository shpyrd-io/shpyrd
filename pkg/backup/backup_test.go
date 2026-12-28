package backup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	"sigs.k8s.io/yaml"

	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// RFC-0037: the export carries the install record, cluster objects, every
// project's objects and state Secrets, and the source archives; the age
// round trip needs the passphrase.
func TestExportEncryptReadRoundTrip(t *testing.T) {
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sources/abc1230000000000000000000000000000000000000000000000000000000000.tgz" {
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
		"spec":     map[string]interface{}{"source": map[string]interface{}{"blob": map[string]interface{}{"sha256": "abc1230000000000000000000000000000000000000000000000000000000000", "url": "http://shpyrd-server.shpyrd-system.svc/api/sources/abc1230000000000000000000000000000000000000000000000000000000000.tgz"}}},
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
	if _, _, err := st.BlockAccount(context.Background(), store.AccountBlock{Account: store.Account{Issuer: "https://idp.test", Subject: "u1"}, Reason: "abuse", BlockedBy: "op"}); err != nil {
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
	if a.Manifest.Cluster != "dev" || string(a.Files["sources/abc1230000000000000000000000000000000000000000000000000000000000.tgz"]) != "tarball" {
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
	var blocks []store.AccountBlock
	if err := json.Unmarshal(a.Files[AccountBlocksPath], &blocks); err != nil || len(blocks) != 1 || blocks[0].Subject != "u1" || blocks[0].BlockedBy != "op" {
		t.Errorf("account blocks = %s, %v", a.Files[AccountBlocksPath], err)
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
		AccountBlocksPath:                      []byte(`[{"id":"1","issuer":"https://idp.test","connector":"c","subject":"u1","reason":"abuse","blockedBy":"op"},{"id":"2","issuer":"https://idp.test","subject":"u2","reason":" "},{"id":"3","issuer":"https://idp.test","subject":"u3","reason":"x"}]`),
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
	var blocked []store.AccountBlock
	r := &Restorer{Dynamic: dyn, Archive: a, System: true,
		BlockAccount: func(_ context.Context, b store.AccountBlock) error {
			if len(imported.Teams)+len(byWorkspace) > 0 {
				t.Error("people came back before the blocks")
			}
			if len(dyn.Actions()) > 0 {
				t.Error("the platform's settings came back before the blocks")
			}
			if b.Subject == "u3" {
				return errors.New("no")
			}
			blocked = append(blocked, b)
			return nil
		},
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
	if res.Created != 8 || res.Sources != 1 || uploaded["abc123"] != 7 || len(res.Projects) != 1 {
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
	if len(blocked) != 2 || blocked[0].Connector != "c" || blocked[0].BlockedBy != "op" || blocked[0].Reason != "abuse" || blocked[1].Subject != "u2" || strings.TrimSpace(blocked[1].Reason) == "" {
		t.Errorf("blocks = %+v", blocked)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "u3") {
		t.Errorf("warnings = %q", res.Warnings)
	}
	if res.Created != 8 {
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
		case "/api/sources/5151515151515151515151515151515151515151515151515151515151515151.tgz":
			w.Header().Set("Content-Length", fmt.Sprint(len(big)))
			_, _ = w.Write([]byte(big))
		case "/api/sources/c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4.tgz":
			w.(http.Flusher).Flush() // no length: chunked
			_, _ = w.Write([]byte("short"))
		case "/api/sources/b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0.tgz":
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
	f, man, err := exporter("5151515151515151515151515151515151515151515151515151515151515151", "c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4").ExportEncrypted(context.Background(), dir, "correct horse")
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
	if string(a.Files["sources/5151515151515151515151515151515151515151515151515151515151515151.tgz"]) != big || string(a.Files["sources/c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4.tgz"]) != "short" || a.Manifest.Cluster != "dev" {
		t.Errorf("sources: sized=%d chunked=%q cluster=%s", len(a.Files["sources/5151515151515151515151515151515151515151515151515151515151515151.tgz"]), a.Files["sources/c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4c4.tgz"], a.Manifest.Cluster)
	}

	// One project's source that is gone, or was never here, does not cost
	// the others their backup.
	at["e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1"] = "https://builds.example.test"
	if man, err := exporter("5151515151515151515151515151515151515151515151515151515151515151", "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", "e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1").Export(context.Background(), io.Discard); err != nil || man.Sources != 1 || strings.Join(man.MissingSources, " ") != "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1" {
		t.Errorf("a source is gone: %+v %v", man, err)
	}
	if man, err := exporter("e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1").Export(context.Background(), io.Discard); err != nil || len(man.MissingSources) != 0 {
		t.Errorf("a source elsewhere: %+v %v", man, err)
	}
	// One archive, and it is gone: a small install still has its backup.
	if man, err := exporter("a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1").Export(context.Background(), io.Discard); err != nil || strings.Join(man.MissingSources, " ") != "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1" {
		t.Errorf("the only source is gone: %+v %v", man, err)
	}

	// A store that has none of them, or that fails, ends the export, and the
	// half-written file is removed.
	failed := t.TempDir()
	for what, shas := range map[string][]string{"none of the 2": {"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", "a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2"}, "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0: 500": {"5151515151515151515151515151515151515151515151515151515151515151", "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"}} {
		if _, _, err := exporter(shas...).ExportEncrypted(context.Background(), failed, "correct horse"); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if left, _ := os.ReadDir(failed); len(left) != 0 {
		t.Errorf("files left after a failed export: %v", left)
	}
}

// A value that is not a SHA-256 in lowercase hex is not a digest: nothing is
// asked of the source server for it and the archive holds no source for it.
// It is listed as missing when the archive is the platform's, and whether the
// export succeeds depends on the other archives only.
func TestExportSkipsAndListsADigestThatIsNotOne(t *testing.T) {
	saved, gone := strings.Repeat("5a", 32), strings.Repeat("60", 32)
	goneToo, broken := strings.Repeat("61", 32), strings.Repeat("b0", 32)
	hex := strings.Repeat("0f", 32)
	var asked []string
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/sources/" + saved + ".tgz":
			_, _ = w.Write([]byte("tarball"))
		case "/api/sources/" + broken + ".tgz":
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

	wrong := []string{
		"%zz", "ab\x7fcd", "ab\ncd", "abc123", hex[:63], hex + "0", hex[:63] + "g",
		strings.ToUpper(hex), "../" + hex, hex + "/x", hex + "?x=1", hex + "#x", hex + "\n",
	}
	for _, bad := range wrong {
		asked = nil
		var buf bytes.Buffer
		man, err := exporter(saved, bad, gone).Export(context.Background(), &buf)
		if err != nil {
			t.Fatalf("%q: %v", bad, err)
		}
		want := []string{bad, gone}
		slices.Sort(want)
		if man.Sources != 1 || !slices.Equal(man.MissingSources, want) {
			t.Errorf("%q: manifest = %+v", bad, man)
		}
		slices.Sort(asked)
		if got := []string{"/api/sources/" + saved + ".tgz", "/api/sources/" + gone + ".tgz"}; !slices.Equal(asked, got) {
			t.Errorf("%q: asked %q", bad, asked)
		}
		a, err := Read(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if got := a.Paths("sources/"); len(got) != 1 || got[0] != "sources/"+saved+".tgz" {
			t.Errorf("%q: sources = %v", bad, got)
		}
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
		for _, shas := range [][]string{{bad}, {bad, gone}} {
			if man, err := exporter(shas...).Export(context.Background(), io.Discard); err != nil || man.Sources != 0 || len(man.MissingSources) != len(shas) {
				t.Errorf("%q: %q: %+v %v", bad, shas, man, err)
			}
		}
		// It neither saves nor fails an export the others decide.
		for what, shas := range map[string][]string{"none of the 2": {bad, gone, goneToo}, broken + ": 500": {bad, broken}} {
			if _, err := exporter(shas...).Export(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), what) {
				t.Errorf("%q: %s: %v", bad, what, err)
			}
		}

		at[bad] = "https://builds.example.test"
		if man, err := exporter(saved, bad).Export(context.Background(), io.Discard); err != nil || man.Sources != 1 || len(man.MissingSources) != 0 {
			t.Errorf("%q elsewhere: %+v %v", bad, man, err)
		}
		delete(at, bad)
	}

	// A source server address that cannot be parsed ends the export, and the
	// error does not carry the query of an app's address.
	for _, sha := range []string{saved, "%zz"} {
		e := exporter(sha)
		e.SourceBase = "http://%zz"
		if _, err := e.Export(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), `source server address "http://%zz"`) {
			t.Errorf("a wrong server address: %v", err)
		}
	}
}

// Every string of an exported object reads back as it was, as a value and as
// a key, and so does everything around it; each document of the archive's
// files is YAML on its own.
func TestExportedObjectsReadBackAsTheyWere(t *testing.T) {
	chars := []string{"\x00", "\t", "\n", "\r", "\r\n", "\x7f", "\u00a0", "\u2028", "\u2029", "\ufeff", "\ufffe", "\uffff", "\U0001F6A2"}
	for r := rune(1); r <= 0x1f; r++ {
		chars = append(chars, string(r))
	}
	for r := rune(0x80); r <= 0x9f; r++ {
		chars = append(chars, string(r))
	}
	values := []string{
		"", " ", "   ", " lead", "trail ", "\nlead", "\n\nlead", "trail\n", "trail\n\n\n", "a\n---\nb", "---", "\n---\n",
		"true", "null", "~", "123", "1e3", "yes", "<<", "- a", "a: b", "# c", "\"q\"", `back\slash \u0041`, "<&>",
		"shpyrd.io/project: other",
	}
	for _, c := range chars {
		values = append(values, c, "a"+c+"b", c+"b", "a"+c)
	}
	asValues := func() []interface{} {
		var out []interface{}
		for _, v := range values {
			out = append(out, v)
		}
		return out
	}
	stringMap := func() map[string]string {
		out := map[string]string{"true": "true", "null": "null", "123": "123", strings.Repeat("k", 2000): "long"}
		for i, v := range values {
			out[v] = v
			out[fmt.Sprint("v", i)] = v
		}
		return out
	}
	spec := func() map[string]interface{} {
		byKey := map[string]interface{}{}
		for k, v := range stringMap() {
			byKey[k] = v
		}
		return map[string]interface{}{
			"byKey": byKey, "list": asValues(),
			"nested": []interface{}{map[string]interface{}{"a": []interface{}{[]interface{}{"x\u0085", int64(1)}, map[string]interface{}{}, []interface{}{}}, "b": byKey}},
			"number": int64(9007199254740993), "negative": int64(-3), "fraction": 1.5, "large": 1e21,
			"yes": true, "no": false, "none": nil, "emptyMap": map[string]interface{}{}, "emptyList": []interface{}{},
			"zz": "the last field\n\n",
		}
	}
	object := func(kind, namespace, name string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "shpyrd.io/v1alpha1", "kind": kind, "spec": spec()}}
		u.SetName(name)
		u.SetNamespace(namespace)
		u.SetAnnotations(stringMap())
		return u
	}
	app, team := object("App", "app-shop", "shop"), object("Team", "", "platform")

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop", Labels: map[string]string{"shpyrd.io/project": "shop"}, Annotations: stringMap()}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shop-env", Namespace: "app-shop", Labels: map[string]string{"shpyrd.io/app": "shop"}, Annotations: stringMap()},
		Data: map[string][]byte{"zz": []byte("v\n\n")}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "shpyrd-install", Namespace: "shpyrd-system"}, Data: stringMap()}
	cm.Data["zz"] = "the last field\n\n"
	global := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shpyrd-global-env", Namespace: "shpyrd-system", Annotations: stringMap()}}

	// Nothing cluster-scoped is listed today; list one kind for this test.
	teams := schema.GroupVersionResource{Group: "shpyrd.io", Version: "v1alpha1", Resource: "teams"}
	before := clusterKinds
	clusterKinds = []schema.GroupVersionResource{teams}
	defer func() { clusterKinds = before }()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		teams: "TeamList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "apps"}:      "AppList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "volumes"}:   "VolumeList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "postgres"}:  "PostgresList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "redis"}:     "RedisList",
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "logdrains"}: "LogDrainList",
		{Group: "dex.coreos.com", Version: "v1", Resource: "passwords"}:  "PasswordList",
		{Group: "dex.coreos.com", Version: "v1", Resource: "connectors"}: "ConnectorList",
	}, app, team)
	e := &Exporter{Kube: kubefake.NewSimpleClientset(ns, secret, cm, global), Dynamic: dyn, SystemNamespace: "shpyrd-system", Cluster: "dev"}
	var buf bytes.Buffer
	if _, err := e.Export(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	a, err := Read(&buf)
	if err != nil {
		t.Fatal(err)
	}

	typed := func(obj interface{}, kind string) *unstructured.Unstructured {
		u, err := toUnstructured(obj, "v1", kind)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	for path, want := range map[string]*unstructured.Unstructured{
		"projects/app-shop/apps.yaml":          app.DeepCopy(),
		"cluster/teams.yaml":                   team.DeepCopy(),
		"projects/app-shop/namespace.yaml":     typed(ns, "Namespace"),
		"projects/app-shop/secrets.yaml":       typed(secret, "Secret"),
		"system/configmap-shpyrd-install.yaml": typed(cm, "ConfigMap"),
		"system/secret-shpyrd-global-env.yaml": typed(global, "Secret"),
	} {
		clean(want)
		got, err := a.Objects(path)
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v %d", path, err, len(got))
		}
		if !reflect.DeepEqual(got[0].Object, want.Object) {
			t.Errorf("%s: read back differs:\n%#v\nwant\n%#v", path, got[0].Object, want.Object)
		}
		// A YAML parser reads the document as it stands.
		var plain, expected map[string]interface{}
		if err := yaml.Unmarshal(a.Files[path], &plain); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		j, err := json.Marshal(want.Object)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(j, &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(plain, expected) {
			t.Errorf("%s: a YAML parser reads something else", path)
		}
	}
}
