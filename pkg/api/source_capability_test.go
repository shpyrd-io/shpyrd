package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/projectarchive"
)

// A source archive is read with the capability in its URL, on every path:
// the digest names it and opens nothing.
func TestASourceIsReadOnlyWithItsCapability(t *testing.T) {
	app := sampleApp("shop", shpyrdv1.PhasePending)
	app.Spec.Source, app.Status.Image, app.Status.URL = nil, "", ""
	s, cr := newTestServer(t, nil, []client.Object{app})
	s.sources = &SourceStore{Dir: t.TempDir(), BaseURL: "http://sources.internal", SigningKey: []byte("key")}
	info, err := s.sources.Put(strings.NewReader("the source"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.sources.Put(strings.NewReader("another source"))
	if err != nil {
		t.Fatal(err)
	}
	good := &shpyrdv1.BlobSource{URL: info.URL, SHA256: info.SHA256}
	bad := map[string]*shpyrdv1.BlobSource{
		"no capability":              {URL: strings.Split(info.URL, "?")[0], SHA256: info.SHA256},
		"another archive's":          {URL: other.URL, SHA256: info.SHA256},
		"another's, on this archive": {URL: strings.Replace(other.URL, other.SHA256, info.SHA256, 1), SHA256: info.SHA256},
	}

	export := func(blob *shpyrdv1.BlobSource) (string, error) {
		t.Helper()
		b, err := projectarchive.New(t.TempDir(), projectarchive.DefaultLimit)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		m := &projectArchiveMetadata{Spec: shpyrdv1.AppSpec{Source: &shpyrdv1.Source{Blob: blob}}}
		if err := s.exportProjectBlob(t.Context(), b, m); err != nil {
			return "", err
		}
		f, err := b.Open(m.SourceEntry)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		raw, _ := io.ReadAll(f)
		return string(raw), nil
	}
	restore := func(blob *shpyrdv1.BlobSource) int {
		t.Helper()
		b, err := projectarchive.New(t.TempDir(), projectarchive.DefaultLimit)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		raw, _ := json.Marshal(projectArchiveMetadata{Name: "shop", Config: map[string][]byte{}, Spec: shpyrdv1.AppSpec{Source: &shpyrdv1.Source{Blob: blob}}})
		if err := b.Add(t.Context(), "project.json", bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := b.Write(t.Context(), &out); err != nil {
			t.Fatal(err)
		}
		return do(t, s, "POST", "/api/project-archives/shop/restore", out.String(), true).Code
	}
	deploy := func(blob *shpyrdv1.BlobSource) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"blob": blob})
		return do(t, s, "POST", "/api/projects/shop/deploy", string(body), true).Code
	}

	for what, blob := range bad {
		if got, err := export(blob); err == nil {
			t.Errorf("export, %s: %q", what, got)
		}
		if code := restore(blob); code != http.StatusBadRequest {
			t.Errorf("restore, %s: %d", what, code)
		}
		if code := deploy(blob); code != http.StatusBadRequest {
			t.Errorf("deploy, %s: %d", what, code)
		}
		got := &shpyrdv1.App{}
		if err := cr.Get(t.Context(), types.NamespacedName{Namespace: app.Namespace, Name: app.Name}, got); err != nil || got.Spec.Source != nil {
			t.Errorf("%s: the project's source = %+v, %v", what, got.Spec.Source, err)
		}
	}
	// An address elsewhere is a deploy like any other, and is not exported
	// as an archive kept here.
	elsewhere := &shpyrdv1.BlobSource{URL: "https://files.example.test/" + info.SHA256 + ".tgz", SHA256: info.SHA256}
	if got, err := export(elsewhere); err == nil {
		t.Errorf("export, an address elsewhere: %q", got)
	}
	if got, err := export(good); err != nil || got != "the source" {
		t.Errorf("export of the project's own source = %q, %v", got, err)
	}
	if code := deploy(good); code >= 300 {
		t.Errorf("deploy of an uploaded source: %d", code)
	}
}
