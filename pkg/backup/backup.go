// Package backup exports the platform's state (RFC-0037): every shpyrd
// object, the config var Secrets and release snapshots, memberships, local
// accounts and the install record, plus the source archives builds need,
// as one tarball encrypted with age, and restores it on a fresh cluster.
// Data of databases and volumes has its own RFCs.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"filippo.io/age"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/objectstore"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// FormatVersion of the archive layout.
const FormatVersion = 1

// sourceDigest is the name the source store keeps an archive under.
var sourceDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Manifest describes an archive.
type Manifest struct {
	Version       int       `json:"version"`
	CreatedAt     time.Time `json:"createdAt"`
	Cluster       string    `json:"cluster"`
	Domain        string    `json:"domain,omitempty"`
	Profile       string    `json:"profile"`
	ShpyrdVersion string    `json:"shpyrdVersion"`
	Projects      []string  `json:"projects"`
	Objects       int       `json:"objects"`
	Sources       int       `json:"sources"`
	// MissingSources are the archives an app builds from that are not in the
	// backup, as the app names them: the platform's store no longer has them,
	// or the digest is not a SHA-256 in lowercase hex.
	MissingSources []string `json:"missingSources,omitempty"`
}

// Kinds exported, in restore order. Namespaced ones are read from every
// project namespace; the cluster-scoped ones once.
var (
	projectKinds = []schema.GroupVersionResource{
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "apps"},
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "volumes"},
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "postgres"},
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "redis"},
		{Group: "shpyrd.io", Version: "v1alpha1", Resource: "logdrains"},
	}
	// Teams and grants live in the control-plane store since RFC-0033 and
	// travel as cluster/store.json; nothing cluster-scoped is left to list.
	clusterKinds = []schema.GroupVersionResource{}
	systemKinds  = []schema.GroupVersionResource{
		{Group: "dex.coreos.com", Version: "v1", Resource: "passwords"},
		{Group: "dex.coreos.com", Version: "v1", Resource: "connectors"},
	}
	// System objects worth carrying: the install record (for the operator
	// to read back what the cluster was: profile, domain, settings), the
	// size catalog and the global config vars. Not the admin token: the
	// server reads it at start, and the CLI reads whatever the new cluster
	// has.
	systemConfigMaps = []string{"shpyrd-install", "shpyrd-sizes"}
	systemSecrets    = []string{shpyrdv1.GlobalEnvSecretName, "sources-signing"}
)

// Exporter reads the cluster.
type Exporter struct {
	Kube            kubernetes.Interface
	Dynamic         dynamic.Interface
	SystemNamespace string
	// SourceBase is the server's in-cluster URL for source archives
	// (http://shpyrd-server.shpyrd-system.svc); empty skips sources.
	SourceBase string
	HTTP       *http.Client
	// Store is the control-plane database; nil skips it.
	Store store.Store
	// Domain, Cluster, Profile and Version describe the origin in the
	// manifest; the domain names the archives (cluster names default to
	// "shpyrd", domains are one per platform).
	Domain  string
	Cluster string
	Profile string
	Version string
}

// ArchiveName names an archive after the platform and the time.
func (e *Exporter) ArchiveName(at time.Time) string {
	base := e.Domain
	if base == "" {
		base = e.Cluster
	}
	if base == "" {
		base = "shpyrd"
	}
	return fmt.Sprintf("%s-%s.tar.gz.age", base, at.Format("20060102-150405"))
}

// Export writes the tar.gz archive (unencrypted) to w and returns its manifest.
func (e *Exporter) Export(ctx context.Context, w io.Writer) (*Manifest, error) {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	man := &Manifest{Version: FormatVersion, CreatedAt: time.Now().UTC(), Cluster: e.Cluster, Domain: e.Domain, Profile: e.Profile, ShpyrdVersion: e.Version}
	add := func(name string, data []byte) error {
		hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: man.CreatedAt, Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	// A source archive streams into the tar when the server says how long
	// it is (the header needs the size up front); one without a length is
	// read into memory first. The sources are the bulk of an archive.
	addSource := func(name string, resp *http.Response) error {
		if resp.ContentLength < 0 {
			data, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			return add(name, data)
		}
		hdr := &tar.Header{Name: name, Mode: 0o600, Size: resp.ContentLength, ModTime: man.CreatedAt, Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := io.Copy(tw, resp.Body)
		return err
	}
	addObjects := func(name string, items []unstructured.Unstructured) error {
		if len(items) == 0 {
			return nil
		}
		var buf bytes.Buffer
		for _, it := range items {
			clean(&it)
			b, err := toYAML(it.Object)
			if err != nil {
				return err
			}
			buf.WriteString("---\n")
			buf.Write(b)
		}
		man.Objects += len(items)
		return add(name, buf.Bytes())
	}

	// System: the install record and friends.
	for _, name := range systemConfigMaps {
		cm, err := e.Kube.CoreV1().ConfigMaps(e.SystemNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		u, _ := toUnstructured(cm, "v1", "ConfigMap")
		if err := addObjects("system/configmap-"+name+".yaml", []unstructured.Unstructured{*u}); err != nil {
			return nil, err
		}
	}
	for _, name := range systemSecrets {
		sec, err := e.Kube.CoreV1().Secrets(e.SystemNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		u, _ := toUnstructured(sec, "v1", "Secret")
		if err := addObjects("system/secret-"+name+".yaml", []unstructured.Unstructured{*u}); err != nil {
			return nil, err
		}
	}
	for _, gvr := range systemKinds {
		list, err := e.Dynamic.Resource(gvr).Namespace(e.SystemNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			continue // extension not installed
		}
		if err := addObjects("system/"+gvr.Resource+".yaml", list.Items); err != nil {
			return nil, err
		}
	}
	for _, gvr := range clusterKinds {
		list, err := e.Dynamic.Resource(gvr).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", gvr.Resource, err)
		}
		if err := addObjects("cluster/"+gvr.Resource+".yaml", list.Items); err != nil {
			return nil, err
		}
	}
	// The control-plane store: the workspace, its people, teams and grants
	// (cluster/store.json), and every explicit workspace's the same way
	// (cluster/workspaces/<slug>.json), with the workspace row itself so a
	// restore onto a fresh cluster recreates it (RFC-0033).
	if e.Store != nil {
		dump, err := e.Store.Export(ctx, store.DefaultWorkspace)
		if err != nil {
			return nil, fmt.Errorf("export store: %w", err)
		}
		raw, err := json.MarshalIndent(dump, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := add("cluster/store.json", raw); err != nil {
			return nil, err
		}
		man.Objects += len(dump.Teams) + len(dump.Grants)
		workspaces, err := e.Store.ListWorkspaces(ctx)
		if err != nil {
			return nil, fmt.Errorf("list workspaces: %w", err)
		}
		for _, ws := range workspaces {
			if ws.Slug == store.DefaultWorkspace {
				continue
			}
			dump, err := e.Store.Export(ctx, ws.Slug)
			if err != nil {
				return nil, fmt.Errorf("export workspace %s: %w", ws.Slug, err)
			}
			raw, err := json.MarshalIndent(dump, "", "  ")
			if err != nil {
				return nil, err
			}
			if err := add("cluster/workspaces/"+ws.Slug+".json", raw); err != nil {
				return nil, err
			}
			man.Objects += 1 + len(dump.Teams) + len(dump.Grants)
		}
		// Who is blocked across the platform (shpyrd-spec-010): of no
		// workspace, so in no workspace's dump.
		blocks, err := e.Store.ListAccountBlocks(ctx)
		if err != nil {
			return nil, fmt.Errorf("list account blocks: %w", err)
		}
		if len(blocks) > 0 {
			raw, err := json.MarshalIndent(blocks, "", "  ")
			if err != nil {
				return nil, err
			}
			if err := add(AccountBlocksPath, raw); err != nil {
				return nil, err
			}
			man.Objects += len(blocks)
		}
		// The tombstones (#274), so a restore of this archive knows which
		// workspaces were deleted on purpose and does not bring them back.
		if dead, err := e.Store.ListDeletedWorkspaces(ctx); err == nil && len(dead) > 0 {
			raw, err := json.MarshalIndent(dead, "", "  ")
			if err != nil {
				return nil, err
			}
			if err := add(DeletedWorkspacesPath, raw); err != nil {
				return nil, err
			}
		}
	}

	// Projects: every namespace carrying the project label.
	nsList, err := e.Kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: shpyrdv1.LabelProject})
	if err != nil {
		return nil, fmt.Errorf("list project namespaces: %w", err)
	}
	sources, elsewhere := map[string]string{}, map[string]bool{}
	for _, ns := range nsList.Items {
		man.Projects = append(man.Projects, ns.Labels[shpyrdv1.LabelProject])
		nsCopy := ns
		nsCopy.Spec = corev1.NamespaceSpec{}
		u, _ := toUnstructured(&nsCopy, "v1", "Namespace")
		if err := addObjects("projects/"+ns.Name+"/namespace.yaml", []unstructured.Unstructured{*u}); err != nil {
			return nil, err
		}
		for _, gvr := range projectKinds {
			list, err := e.Dynamic.Resource(gvr).Namespace(ns.Name).List(ctx, metav1.ListOptions{})
			if err != nil {
				continue
			}
			if gvr.Resource == "apps" {
				for _, app := range list.Items {
					if u, ok, _ := unstructured.NestedString(app.Object, "spec", "source", "blob", "sha256"); ok && u != "" {
						at, _, _ := unstructured.NestedString(app.Object, "spec", "source", "blob", "url")
						if ours := objectstore.SameSourceHost(at, e.SourceBase); ours || sources[u] == "" {
							sources[u], elsewhere[u] = at, !ours
						}
					}
				}
			}
			if err := addObjects("projects/"+ns.Name+"/"+gvr.Resource+".yaml", list.Items); err != nil {
				return nil, err
			}
		}
		// The platform's Secrets: config vars (shpyrd.io/app) and what
		// else it manages. Not the ones controllers regenerate (registry
		// credential, bucket keys, TLS), not other operators' (CNPG's
		// own), and not release snapshots: the release history does not
		// travel (a restored app starts at v1).
		secrets, err := e.Kube.CoreV1().Secrets(ns.Name).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		var keep []unstructured.Unstructured
		for _, sec := range secrets.Items {
			_, ofApp := sec.Labels[shpyrdv1.LabelApp]
			if !ofApp && sec.Labels[shpyrdv1.LabelManagedBy] != "shpyrd" {
				continue
			}
			if _, snapshot := sec.Labels[shpyrdv1.LabelRelease]; snapshot || !backupWorthy(sec.Name) {
				continue
			}
			u, _ := toUnstructured(&sec, "v1", "Secret")
			keep = append(keep, *u)
		}
		if err := addObjects("projects/"+ns.Name+"/secrets.yaml", keep); err != nil {
			return nil, err
		}
	}
	sort.Strings(man.Projects)

	// Source archives builds run from: content-addressed, fetched from the
	// server the way kpack fetches them. One that is gone, or whose digest is
	// not one, is said in the manifest, and does not cost everyone the backup;
	// when more than one is gone and none can be had, it is the store that
	// does not answer, and the export fails. An app may build from an archive
	// elsewhere, which is not the platform's to keep.
	unasked := 0 // listed as missing without asking the store
	if e.SourceBase != "" {
		base := strings.TrimRight(e.SourceBase, "/")
		if _, err := url.Parse(base); err != nil {
			return nil, fmt.Errorf("source server address %q cannot be parsed", e.SourceBase)
		}
		httpc := e.HTTP
		if httpc == nil {
			httpc = &http.Client{Timeout: 2 * time.Minute}
		}
		for sha, sourceURL := range sources {
			if !sourceDigest.MatchString(sha) {
				if !elsewhere[sha] {
					man.MissingSources = append(man.MissingSources, sha)
					unasked++
				}
				continue
			}
			sourceQuery := ""
			if u, err := url.Parse(sourceURL); err == nil && u.RawQuery != "" {
				sourceQuery = "?" + u.RawQuery
			}
			req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/sources/"+sha+".tgz"+sourceQuery, nil)
			if err != nil {
				// The error quotes the whole address, its query included.
				return nil, fmt.Errorf("source %s: no request can be made to %q", sha, e.SourceBase)
			}
			resp, err := httpc.Do(req)
			if err != nil {
				return nil, fmt.Errorf("source %s: %w", sha, err)
			}
			if resp.StatusCode == http.StatusNotFound {
				resp.Body.Close()
				if !elsewhere[sha] {
					man.MissingSources = append(man.MissingSources, sha)
				}
				continue
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				return nil, fmt.Errorf("source %s: %s", sha, resp.Status)
			}
			err = addSource("sources/"+sha+".tgz", resp)
			resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("source %s: %w", sha, err)
			}
			man.Sources++
		}
	}

	sort.Strings(man.MissingSources)
	if gone := len(man.MissingSources) - unasked; man.Sources == 0 && gone > 1 {
		return nil, fmt.Errorf("the source store has none of the %d archives the projects build from", gone)
	}

	mb, _ := json.MarshalIndent(man, "", "  ")
	if err := add("manifest.json", mb); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return man, gz.Close()
}

// ExportEncrypted writes the archive, encrypted with the passphrase, to a
// temporary file in dir ("" is the system's) and returns it open at its
// start with the manifest, ready to upload with its size known. The archive
// is never held in memory as a whole: the daily job buffered it and was
// killed at its memory limit on every run (#119). The caller closes and
// removes the file.
func (e *Exporter) ExportEncrypted(ctx context.Context, dir, passphrase string) (*os.File, *Manifest, error) {
	f, err := os.CreateTemp(dir, "platform-backup-*.tar.gz.age")
	if err != nil {
		return nil, nil, err
	}
	man, err := e.exportEncrypted(ctx, f, passphrase)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, nil, err
	}
	return f, man, nil
}

func (e *Exporter) exportEncrypted(ctx context.Context, w io.Writer, passphrase string) (*Manifest, error) {
	enc, err := Encrypt(w, passphrase)
	if err != nil {
		return nil, err
	}
	man, err := e.Export(ctx, enc)
	if err != nil {
		return nil, fmt.Errorf("export: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return man, nil
}

// backupWorthy says whether a managed Secret in a project namespace is
// state (config vars, release snapshots, bound vars) rather than something
// a controller regenerates on the new cluster.
func backupWorthy(name string) bool {
	switch {
	case name == "shpyrd-registry", strings.HasSuffix(name, "-object-storage"), strings.HasSuffix(name, "-tls"):
		return false
	}
	return true
}

// toYAML writes an object as a YAML document that reads back as it is,
// whatever its strings hold: maps and lists one entry per line, every string
// quoted on its own line with what YAML does not take as it is escaped.
func toYAML(object map[string]interface{}) ([]byte, error) {
	j, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	// Only maps, lists and scalars from here on.
	var v map[string]interface{}
	if err := utiljson.Unmarshal(j, &v); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeYAML(&buf, v, ""); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// plainKey is a map key YAML reads as that same string without quotes;
// wordKey are the ones among them it reads as something else.
var (
	plainKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._/-]{0,500}$`)
	wordKey  = regexp.MustCompile(`(?i)^(y|n|yes|no|on|off|true|false|null)$`)
)

// writeYAML writes a non-empty map or list in block style.
func writeYAML(buf *bytes.Buffer, v interface{}, indent string) error {
	entry := func(head string, value interface{}) error {
		buf.WriteString(indent + head)
		m, isMap := value.(map[string]interface{})
		l, isList := value.([]interface{})
		if isMap && len(m) > 0 || isList && len(l) > 0 {
			buf.WriteByte('\n')
			return writeYAML(buf, value, indent+"  ")
		}
		s, err := scalarYAML(value)
		if err != nil {
			return err
		}
		buf.WriteString(" " + s + "\n")
		return nil
	}
	switch v := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			key := k
			if !plainKey.MatchString(k) || wordKey.MatchString(k) {
				var err error
				if key, err = scalarYAML(k); err != nil {
					return err
				}
			}
			head := key + ":"
			// YAML takes a key of more than 1024 characters only marked.
			if utf8.RuneCountInString(key) > 1000 {
				buf.WriteString(indent + "? " + key + "\n")
				head = ":"
			}
			if err := entry(head, v[k]); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, item := range v {
			if err := entry("-", item); err != nil {
				return err
			}
		}
	}
	return nil
}

// scalarYAML is the JSON form of a scalar or an empty map or list, which is
// also YAML once the characters JSON leaves raw and YAML does not are escaped.
func scalarYAML(v interface{}) (string, error) {
	var j bytes.Buffer
	enc := json.NewEncoder(&j)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	var out strings.Builder
	for _, r := range strings.TrimSuffix(j.String(), "\n") {
		if r >= 0x7f && r <= 0x9f || r == 0xfeff || r == 0xfffe || r == 0xffff {
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	return out.String(), nil
}

// clean strips what does not survive a move between clusters.
func clean(u *unstructured.Unstructured) {
	unstructured.RemoveNestedField(u.Object, "status")
	meta := u.Object["metadata"].(map[string]interface{})
	for _, k := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "ownerReferences", "selfLink", "finalizers", "deletionTimestamp", "deletionGracePeriodSeconds"} {
		delete(meta, k)
	}
	if ann, ok := meta["annotations"].(map[string]interface{}); ok {
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		if len(ann) == 0 {
			delete(meta, "annotations")
		}
	}
}

func toUnstructured(obj interface{}, apiVersion, kind string) (*unstructured.Unstructured, error) {
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal(b, &u.Object); err != nil {
		return nil, err
	}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	return u, nil
}

// Encrypt wraps the archive with age (scrypt passphrase).
func Encrypt(w io.Writer, passphrase string) (io.WriteCloser, error) {
	r, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	return age.Encrypt(w, r)
}

// Decrypt opens an age-encrypted archive.
func Decrypt(r io.Reader, passphrase string) (io.Reader, error) {
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, err
	}
	out, err := age.Decrypt(r, id)
	if err != nil {
		return nil, fmt.Errorf("decrypt: %w (wrong passphrase?)", err)
	}
	return out, nil
}

// Archive is a decoded backup.
type Archive struct {
	Manifest Manifest
	Files    map[string][]byte // path -> content
}

// Read parses a decrypted tar.gz archive.
func Read(r io.Reader) (*Archive, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("archive: %w", err)
	}
	tr := tar.NewReader(gz)
	a := &Archive{Files: map[string][]byte{}}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		a.Files[hdr.Name] = data
	}
	if m, ok := a.Files["manifest.json"]; ok {
		if err := json.Unmarshal(m, &a.Manifest); err != nil {
			return nil, fmt.Errorf("manifest: %w", err)
		}
	} else {
		return nil, fmt.Errorf("not a shpyrd backup (no manifest)")
	}
	return a, nil
}

// Objects decodes the YAML documents of a file.
func (a *Archive) Objects(path string) ([]unstructured.Unstructured, error) {
	data, ok := a.Files[path]
	if !ok {
		return nil, nil
	}
	var out []unstructured.Unstructured
	for _, doc := range strings.Split(string(data), "\n---\n") {
		doc = strings.TrimSpace(strings.TrimPrefix(doc, "---"))
		if doc == "" {
			continue
		}
		u := unstructured.Unstructured{}
		j, err := yaml.YAMLToJSON([]byte(doc))
		if err == nil {
			// Whole numbers stay whole, as the cluster holds them.
			err = utiljson.Unmarshal(j, &u.Object)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if u.GetKind() != "" {
			out = append(out, u)
		}
	}
	return out, nil
}

// Paths lists files with a prefix, sorted.
// AccountBlocksPath is where an archive lists the accounts blocked across the
// platform.
const AccountBlocksPath = "cluster/account-blocks.json"

// DeletedWorkspacesPath is where an archive lists the workspaces deleted
// before it was made (#274): the tombstones, as store.Workspace rows.
const DeletedWorkspacesPath = "cluster/deleted-workspaces.json"

// DeletedWorkspaces reads the tombstones the archive carries, by slug.
func (a *Archive) DeletedWorkspaces() map[string]store.Workspace {
	out := map[string]store.Workspace{}
	raw, ok := a.Files[DeletedWorkspacesPath]
	if !ok {
		return out
	}
	var dead []store.Workspace
	if json.Unmarshal(raw, &dead) != nil {
		return out
	}
	for _, w := range dead {
		out[w.Slug] = w
	}
	return out
}

func (a *Archive) Paths(prefix string) []string {
	var out []string
	for p := range a.Files {
		if strings.HasPrefix(p, prefix) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
