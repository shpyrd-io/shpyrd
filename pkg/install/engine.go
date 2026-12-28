package install

import (
	"context"
	"fmt"
	"io/fs"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"helm.sh/helm/v3/pkg/chart"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/shpyrd-io/shpyrd/deploy"
	"github.com/shpyrd-io/shpyrd/pkg/kube"
)

// DefaultSystemNamespace hosts shpyrd's own components and the install record.
const DefaultSystemNamespace = "shpyrd-system"

// InstallRecordName is the ConfigMap that records what was installed.
const InstallRecordName = "shpyrd-install"

// Options configures an Engine.
type Options struct {
	// Profile selects profiles/<name> in the manifest tree.
	Profile string
	// Vars override the profile variables (e.g. SHPYRD_DOMAIN).
	Vars map[string]string
	// Skip lists components to leave out; Only restricts to the listed ones.
	Skip []string
	Only []string
	// Version is recorded in the cluster and exposed as SHPYRD_VERSION.
	Version string
	// CADir holds the locally generated root CA (hook local-ca).
	CADir string
	// RegistryUser and RegistryPassword are the credentials of a private
	// registry (hook registry-credentials). They are written to a Secret,
	// never to the install record; empty keeps an existing Secret.
	RegistryUser     string
	RegistryPassword string
	// DNS automation credential (RFC-0061): an OCI API signing key of the
	// user in SHPYRD_DNS_USER, written to Secrets by the dns-credentials hook.
	DNSKeyPEM string
	// ImagePullConfig is the Docker config.json of --image-pull-secret-file:
	// credentials for the private registry the server image is pulled from.
	ImagePullConfig []byte
	// BackupCredentials are the KEY=value pairs of --backup-credentials-file
	// (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY) for the backup target; nil
	// keeps what an earlier run stored or relies on the pod's identity.
	BackupCredentials map[string]string
	// RegistryCredentials come from --registry-credentials-file. They must
	// not overwrite the independently scoped platform backup credential.
	GatewayCredentials  map[string]string
	RegistryCredentials map[string]string
	DNSKeyFingerprint   string
	// Tree overrides the embedded manifests (tests, development).
	Tree fs.FS
	// Extensions are the enabled extensions' components, appended to the
	// profile's runlevels (RFC-0002). Their names are recorded as
	// SHPYRD_EXTENSIONS for the server.
	Extensions []ExtensionComponent
	// ProxyProtocolKeep is set by a run that applies only some of the
	// components: it is the PROXY protocol state the external ingress
	// controller has in the cluster (true when on), and the run keeps it,
	// whatever SHPYRD_PROXY_PROTOCOL says. nil is a run that switches the
	// feature as asked (a full run).
	ProxyProtocolKeep *bool
	// Reporter receives progress; defaults to a slog based reporter.
	Reporter Reporter
	Logger   *slog.Logger
}

// ExtensionComponent is a component an enabled extension adds to a runlevel.
type ExtensionComponent struct {
	// Extension is the extension's name (recorded in SHPYRD_EXTENSIONS).
	Extension string
	// Component is the directory under components/ (may be empty when the
	// extension has no cluster component); Runlevel is where it goes.
	Component string
	Runlevel  string
}

// Reporter receives installer progress. Implementations must be safe for
// concurrent use: components in one runlevel run in parallel.
type Reporter interface {
	Runlevel(name string, components []string)
	Step(component, message string)
	Done(component string, took time.Duration)
	Failed(component string, err error)
}

// Engine applies a profile to a cluster.
type Engine struct {
	opts       Options
	log        *slog.Logger
	rep        Reporter
	tree       fs.FS
	kube       *kube.Client
	helm       *helmClient
	applier    *applier
	profile    *Profile
	components map[string]*Component
	vars       map[string]string
	chartMu    sync.Mutex
	// proxyCIDR is the range PROXY headers are believed from, set only when
	// the external controller is installed to expect them.
	proxyCIDR string
	notices   []string
}

// New loads the profile and prepares clients. k may be nil for Export.
func New(k *kube.Client, opts Options) (*Engine, error) {
	if opts.Profile == "" {
		opts.Profile = "local"
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Reporter == nil {
		opts.Reporter = &logReporter{log: opts.Logger}
	}
	if opts.Tree == nil {
		opts.Tree = deploy.FS
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}

	profile, err := LoadProfile(opts.Tree, opts.Profile)
	if err != nil {
		return nil, err
	}
	if err := profile.addExtensions(opts.Extensions); err != nil {
		return nil, err
	}
	comps, err := profile.Components(opts.Tree)
	if err != nil {
		return nil, err
	}
	byName := map[string]*Component{}
	for _, c := range comps {
		byName[c.Name] = c
	}
	for _, name := range append(append([]string{}, opts.Skip...), opts.Only...) {
		if _, ok := byName[name]; !ok {
			return nil, fmt.Errorf("unknown component %q (profile %s has: %s)", name, profile.Name, strings.Join(profile.componentNames(), ", "))
		}
	}

	// Retired components are no longer in the runlevels, but RemoveRetired
	// still needs their manifests to remove the recorded installation.
	for _, name := range profile.Retired {
		if _, ok := byName[name]; ok {
			continue
		}
		c, err := LoadComponent(opts.Tree, name)
		if err != nil {
			return nil, fmt.Errorf("load retired component %s: %w", name, err)
		}
		byName[name] = c
	}

	vars := mergeVars(map[string]string{
		VarProfile:  profile.Name,
		VarVersion:  opts.Version,
		VarSystemNS: DefaultSystemNamespace,
		VarCluster:  "shpyrd",
	}, profile.Vars)
	vars = mergeVars(vars, opts.Vars)
	vars = mergeVars(vars, derivedVars(vars, opts.Extensions))
	if err := validateIntegrationVars(vars); err != nil {
		return nil, err
	}
	internalInInstall := profile.HasComponent(InternalIngressComponent) && !contains(opts.Skip, InternalIngressComponent)
	externalApplied := !contains(opts.Skip, ExternalIngressComponent) && (len(opts.Only) == 0 || contains(opts.Only, ExternalIngressComponent))
	proxyOn, proxyCIDR, proxyNotice, err := resolveProxyProtocol(profile.Name, vars, internalInInstall, opts.ProxyProtocolKeep, externalApplied)
	if err != nil {
		return nil, err
	}
	vars[VarProxyProtocol] = strconv.FormatBool(proxyOn)
	var notices []string
	if proxyNotice != "" {
		notices = append(notices, proxyNotice)
	}
	for _, pair := range [][2]string{{VarGatewayBucket, VarGatewayRegion}, {VarRegistryBucket, VarRegistryRegion}, {VarSourcesBucket, VarSourcesRegion}} {
		if vars[pair[0]] != "" && vars[pair[1]] == "" {
			return nil, fmt.Errorf("%s requires %s", pair[0], pair[1])
		}
	}
	if profile.Name == "oci" {
		for _, pair := range [][2]string{{VarGatewayBucket, VarGatewayEndpoint}, {VarRegistryBucket, VarRegistryEndpoint}, {VarSourcesBucket, VarSourcesEndpoint}} {
			if vars[pair[0]] != "" && vars[pair[1]] == "" {
				return nil, fmt.Errorf("%s requires %s on OCI", pair[0], pair[1])
			}
		}
	}

	hc, err := newHelmClient(k, opts.Logger)
	if err != nil {
		return nil, err
	}

	e := &Engine{
		opts:       opts,
		log:        opts.Logger,
		rep:        opts.Reporter,
		tree:       opts.Tree,
		kube:       k,
		helm:       hc,
		profile:    profile,
		components: byName,
		vars:       vars,
		proxyCIDR:  proxyCIDR,
		notices:    notices,
	}
	if k != nil {
		e.applier = &applier{kube: k, log: opts.Logger}
	}
	return e, nil
}

// Vars returns the effective variables.
func (e *Engine) Vars() map[string]string { return mergeVars(nil, e.vars) }

// Profile returns the loaded profile.
func (e *Engine) Profile() *Profile { return e.profile }

// SystemNamespace is where the install record lives.
func (e *Engine) SystemNamespace() string { return e.vars[VarSystemNS] }

// addExtensions appends the enabled extensions' components to the runlevels
// they name; a component already in the profile is left where it is.
func (p *Profile) addExtensions(exts []ExtensionComponent) error {
	present := map[string]bool{}
	for _, name := range p.componentNames() {
		present[name] = true
	}
	for _, x := range exts {
		if x.Component == "" || present[x.Component] {
			continue
		}
		found := false
		for i := range p.Runlevels {
			if p.Runlevels[i].Name == x.Runlevel {
				p.Runlevels[i].Components = append(p.Runlevels[i].Components, x.Component)
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("extension %s: profile %s has no runlevel %q", x.Extension, p.Name, x.Runlevel)
		}
		present[x.Component] = true
	}
	return nil
}

// HasComponent says the profile installs the named component.
func (p *Profile) HasComponent(name string) bool {
	for _, rl := range p.Runlevels {
		for _, c := range rl.Components {
			if c == name {
				return true
			}
		}
	}
	return false
}

func (p *Profile) componentNames() []string {
	var names []string
	for _, rl := range p.Runlevels {
		names = append(names, rl.Components...)
	}
	return names
}

// selected returns the components of a runlevel after Skip/Only filtering.
func (e *Engine) selected(rl Runlevel) []*Component {
	var out []*Component
	for _, name := range rl.Components {
		if name == "object-storage" && e.vars[VarGatewayBucket] != "" {
			continue
		}
		if contains(e.opts.Skip, name) {
			continue
		}
		if len(e.opts.Only) > 0 && !contains(e.opts.Only, name) {
			continue
		}
		c := e.components[name]
		if c != nil && c.RequiredVar != "" && e.vars[c.RequiredVar] == "" {
			continue // var not set: component is optional, skip silently
		}
		out = append(out, c)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Apply installs every selected component, runlevel by runlevel.
func (e *Engine) Apply(ctx context.Context) error {
	if e.kube == nil {
		return fmt.Errorf("no cluster connection")
	}
	if err := e.checkPools(ctx); err != nil {
		return err
	}
	if err := e.keepRegistryGate(ctx); err != nil {
		return err
	}
	if err := e.ensureNamespace(ctx, e.SystemNamespace()); err != nil {
		return err
	}
	for _, rl := range e.profile.Runlevels {
		comps := e.selected(rl)
		if len(comps) == 0 {
			continue
		}
		names := make([]string, 0, len(comps))
		for _, c := range comps {
			names = append(names, c.Name)
		}
		e.rep.Runlevel(rl.Name, names)

		// A runlevel's components go in parallel — except the platform
		// server, which goes after the others of its runlevel: at start it
		// discovers the kinds they install (KEDA's, Dex's, OpenCost's) and
		// a server that came up first would not see them until restarted.
		others, server := splitServer(comps)
		g, gctx := errgroup.WithContext(ctx)
		for _, c := range others {
			g.Go(func() error { return e.applyAndRecord(gctx, c) })
		}
		if err := g.Wait(); err != nil {
			return err
		}
		if server != nil {
			if err := e.applyAndRecord(ctx, server); err != nil {
				return err
			}
		}
	}
	return e.recordProfile(ctx)
}

// ServerComponent is the platform server's component: the one that runs
// the API and the controllers, applied last in its runlevel.
const ServerComponent = "shpyrd"

// splitServer separates the platform server from the other components of
// a runlevel; server is nil when the runlevel has none.
func splitServer(comps []*Component) (others []*Component, server *Component) {
	for _, c := range comps {
		if c.Name == ServerComponent {
			server = c
			continue
		}
		others = append(others, c)
	}
	return others, server
}

func (e *Engine) applyAndRecord(ctx context.Context, c *Component) error {
	start := time.Now()
	if err := e.applyComponent(ctx, c); err != nil {
		e.rep.Failed(c.Name, err)
		return fmt.Errorf("%s: %w", c.Name, err)
	}
	e.rep.Done(c.Name, time.Since(start))
	return e.record(ctx, c)
}

func (e *Engine) applyComponent(ctx context.Context, c *Component) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration)
	defer cancel()

	for _, h := range c.Hooks {
		hook, ok := hooks[h]
		if !ok {
			return fmt.Errorf("unknown hook %q", h)
		}
		e.rep.Step(c.Name, "running hook "+h)
		if err := hook(ctx, e, c); err != nil {
			return fmt.Errorf("hook %s: %w", h, err)
		}
	}

	if c.Namespace != "" {
		if err := e.ensureNamespace(ctx, c.Namespace); err != nil {
			return err
		}
		if err := e.closePlatformDoor(ctx, c.Namespace); err != nil {
			return err
		}
	}

	if c.Helm != nil {
		e.rep.Step(c.Name, fmt.Sprintf("fetching chart %s %s", c.Helm.Chart, c.Helm.Version))
		ch, vals, err := e.chartAndValues(ctx, c)
		if err != nil {
			return err
		}
		e.rep.Step(c.Name, fmt.Sprintf("installing release %s (%s %s) in %s", c.Helm.Release, ch.Name(), ch.Metadata.Version, c.Namespace))
		if _, err := e.helm.installOrUpgrade(ctx, c.Helm, c.Namespace, ch, vals, e.postRenderer(c), c.Timeout.Duration); err != nil {
			return err
		}
		e.kube.InvalidateCache()
	}

	if c.Kustomize != nil {
		objs, err := e.renderComponent(c)
		if err != nil {
			return err
		}
		e.rep.Step(c.Name, fmt.Sprintf("applying %d objects", len(objs)))
		if err := e.applier.applyAll(ctx, objs, c.Namespace); err != nil {
			return err
		}
	}

	primary, waits := e.componentWaits(ctx, c)
	if primary {
		e.rep.Step(c.Name, "waiting for the primary of cluster "+ControlPlaneCluster)
		if err := e.waitControlPlanePrimary(ctx, c.Namespace); err != nil {
			return err
		}
	}
	for _, w := range waits {
		e.rep.Step(c.Name, "waiting for "+w.String())
		if err := e.applier.waitFor(ctx, w, c.Namespace); err != nil {
			return err
		}
	}
	return nil
}

// chartAndValues fetches the chart and merges the values. The fetch is
// serialised (the Helm cache is not safe for concurrent writers) and tried
// again, with a pause, when it fails; it ends with ctx.
func (e *Engine) chartAndValues(ctx context.Context, c *Component) (*chart.Chart, map[string]interface{}, error) {
	var p string
	for try := 1; ; try++ {
		e.chartMu.Lock()
		var err error
		p, err = e.helm.locateChart(ctx, c.Helm)
		e.chartMu.Unlock()
		if err == nil {
			break
		}
		if try >= e.helm.tries() || ctx.Err() != nil {
			return nil, nil, err
		}
		e.rep.Step(c.Name, fmt.Sprintf("%v; try %d of %d failed, trying again in %s", err, try, e.helm.tries(), e.helm.pause()))
		select {
		case <-time.After(e.helm.pause()):
		case <-ctx.Done():
			return nil, nil, err
		}
	}
	loaded, err := readChart(p)
	if err != nil {
		return nil, nil, err
	}
	vals, err := e.componentValues(c)
	if err != nil {
		return nil, nil, err
	}
	return loaded, vals, nil
}

// componentValues merges the component's values with the profile overlay,
// then applies what configuration decides rather than the profile: Prometheus
// keeps its data on a claim of SHPYRD_MONITORING_SIZE, or on the chart's
// emptyDir when the size is "" (the local profile), as the registry keeps
// its blobs in a bucket or on a claim by SHPYRD_REGISTRY_BUCKET.
func (e *Engine) componentValues(c *Component) (map[string]interface{}, error) {
	vals, err := loadValues(e.tree, valuesFiles(e.tree, c, e.profile.Name), e.vars)
	if err != nil {
		return nil, err
	}
	if c.Name == MonitoringComponent {
		if err := prometheusStorage(vals, e.vars[VarMonitoringSize], e.vars[VarStorageClass]); err != nil {
			return nil, fmt.Errorf("%s: %w", c.Name, err)
		}
		thanosSidecar(vals, e.vars[VarGatewayBucket] != "", e.vars[VarDomain])
	}
	if c.Name == ExternalIngressComponent && e.proxyCIDR != "" {
		proxyProtocolValues(vals, e.proxyCIDR)
	}
	return vals, nil
}

// thanosSidecar gives Prometheus the Thanos sidecar that uploads its blocks
// to the gateway's metrics bucket (storage plan step 7): history survives a
// restart and a disk, and the local retention stays a few days. The
// external label names the cluster so blocks from two clusters in one
// bucket read apart. Without the gateway nothing is added.
func thanosSidecar(vals map[string]interface{}, gateway bool, domain string) {
	if !gateway {
		return
	}
	spec := table(table(vals, "prometheus"), "prometheusSpec")
	spec["thanos"] = map[string]interface{}{
		"objectStorageConfig": map[string]interface{}{
			"existingSecret": map[string]interface{}{"name": ThanosObjstoreSecret, "key": "objstore.yml"},
		},
	}
	labels := table(spec, "externalLabels")
	labels["cluster"] = firstNonEmptyString(domain, "shpyrd")
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// MonitoringComponent runs Prometheus (kube-prometheus-stack).
const MonitoringComponent = "monitoring"

// prometheusStorage gives Prometheus a persistent claim of the size, with
// the class ("" = the cluster default, as the registry and object-storage
// claims take it). The Prometheus operator makes the StatefulSet's claim
// from the template; the installer pins the pod, and so the volume, to the
// platform pool (pools.go). An empty size leaves the values alone: the
// chart's emptyDir, whose history goes with every restart.
func prometheusStorage(vals map[string]interface{}, size, class string) error {
	if size == "" {
		return nil
	}
	if _, err := resource.ParseQuantity(size); err != nil {
		return fmt.Errorf("%s=%q is not a storage size such as 50Gi: %w", VarMonitoringSize, size, err)
	}
	spec := map[string]interface{}{
		"accessModes": []interface{}{"ReadWriteOnce"},
		"resources":   map[string]interface{}{"requests": map[string]interface{}{"storage": size}},
	}
	if class != "" {
		spec["storageClassName"] = class
	}
	table(table(vals, "prometheus"), "prometheusSpec")["storageSpec"] = map[string]interface{}{
		"volumeClaimTemplate": map[string]interface{}{"spec": spec},
	}
	return nil
}

func fileExists(tree fs.FS, name string) bool {
	_, err := fs.Stat(tree, name)
	return err == nil
}

// table returns the nested values table under key, making it when absent.
func table(vals map[string]interface{}, key string) map[string]interface{} {
	if t, ok := vals[key].(map[string]interface{}); ok {
		return t
	}
	t := map[string]interface{}{}
	vals[key] = t
	return t
}

// renderComponent renders the profile overlay when present, else the base,
// with its pods pinned to the component's pool.
func (e *Engine) renderComponent(c *Component) ([]*unstructured.Unstructured, error) {
	dir := path.Join(c.Dir(), c.Kustomize.Path)
	overlay := path.Join("profiles", e.profile.Name, c.Name)
	if _, err := fs.Stat(e.tree, path.Join(overlay, "kustomization.yaml")); err == nil {
		dir = overlay
	}
	// S3 is selected by configuration, not by the profile name. OCI also
	// supports a filesystem registry when no bucket has been configured. The
	// gate is a third choice; a profile may add to any of them.
	if c.Name == "registry" {
		variant := "base"
		if e.vars[VarRegistryBucket] != "" {
			variant = "s3"
		}
		if e.vars[VarRegistryGate] == "true" {
			variant += "-gate"
		}
		dir = path.Join(c.Dir(), variant)
		if of := path.Join(overlay, variant); fileExists(e.tree, path.Join(of, "kustomization.yaml")) {
			dir = of
		}
	}
	objs, err := renderKustomize(e.tree, dir, e.vars)
	if err != nil {
		return nil, err
	}
	if err := pinToPool(objs, e.poolOf(c)); err != nil {
		return nil, fmt.Errorf("%s: %w", c.Name, err)
	}
	if c.Name == autoscalerComponent {
		if err := autoscaleBuildPool(objs, e.vars); err != nil {
			return nil, err
		}
	}
	if c.Name == ServerComponent && e.vars[VarSourcesBucket] != "" {
		return sourcesInBucket(objs, e.vars[VarSourcesSecret])
	}
	if c.Name == controlPlaneStatefulSet && controlPlaneOnCNPG(e.vars) {
		// The control plane on CloudNativePG: the cluster beside the
		// StatefulSet until the data moved, the cluster alone after (the
		// StatefulSet stays behind at zero replicas, unmanaged, until it is
		// removed by hand).
		if e.controlPlaneMovedNow(context.Background(), c.Namespace) {
			objs = nil
		}
		objs = append(objs, controlPlaneObjects(e.vars, c.Namespace)...)
	}
	return objs, nil
}

// componentWaits are what a component waits for, at the apply and in the
// status: its declared waits, or, for the control-plane database on
// CloudNativePG, the cluster's primary (said by the flag; a replica still
// joining holds nothing the install needs) and the StatefulSet until the
// data moved.
func (e *Engine) componentWaits(ctx context.Context, c *Component) (primary bool, waits []WaitSpec) {
	if c.Name == controlPlaneStatefulSet && controlPlaneOnCNPG(e.vars) {
		return true, controlPlaneWaits(c.Namespace, e.controlPlaneMovedNow(ctx, c.Namespace))
	}
	return false, c.Wait
}

// controlPlaneMovedNow reads the control-plane Secret's word on where the
// data is.
func (e *Engine) controlPlaneMovedNow(ctx context.Context, namespace string) bool {
	if e.kube == nil || e.kube.Kube == nil {
		return false
	}
	sec, err := e.kube.Kube.CoreV1().Secrets(namespace).Get(ctx, ControlPlaneDBSecretName, metav1.GetOptions{})
	return err == nil && controlPlaneMoved(sec.Data)
}

func (e *Engine) ensureNamespace(ctx context.Context, name string) error {
	ns := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]interface{}{
			"name":   name,
			"labels": map[string]interface{}{"app.kubernetes.io/managed-by": fieldManager},
		},
	}}
	if err := e.applier.applyOne(ctx, ns, "", false); err != nil {
		return fmt.Errorf("namespace %s: %w", name, err)
	}
	return nil
}

// Export renders every selected component to dir as numbered YAML files plus
// a kustomization.yaml, for GitOps tooling. Helm charts are templated
// client-side.
func (e *Engine) Export(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	kube, err := renderKubeVersion(e.vars)
	if err != nil {
		return err
	}
	var files []string
	n := 0
	closed := map[string]bool{}
	for _, rl := range e.profile.Runlevels {
		for _, c := range e.selected(rl) {
			var objs []*unstructured.Unstructured
			if c.Namespace != "" {
				objs = append(objs, &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "v1", "kind": "Namespace",
					"metadata": map[string]interface{}{"name": c.Namespace},
				}})
				np, err := platformDoor(c.Namespace, e.vars)
				if err != nil {
					return err
				}
				if np != nil && !closed[c.Namespace] {
					closed[c.Namespace] = true
					objs = append(objs, np)
				}
			}
			if c.Helm != nil {
				ch, vals, err := e.chartAndValues(ctx, c)
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
				rendered, err := e.helm.template(ctx, c.Helm, c.Namespace, ch, vals, kube, e.postRenderer(c))
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
				objs = append(objs, rendered...)
			}
			if c.Kustomize != nil {
				rendered, err := e.renderComponent(c)
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
				objs = append(objs, rendered...)
			}
			for _, o := range objs {
				if o.GetNamespace() == "" && c.Namespace != "" && isLikelyNamespaced(o.GetKind()) {
					o.SetNamespace(c.Namespace)
				}
			}
			sortObjects(objs)
			name := fmt.Sprintf("%02d-%s-%s.yaml", n, rl.Name, c.Name)
			n++
			if err := writeObjects(filepath.Join(dir, name), objs); err != nil {
				return err
			}
			files = append(files, name)
			e.rep.Step(c.Name, "exported "+name)
		}
	}
	kust := map[string]interface{}{
		"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind":       "Kustomization",
		"resources":  files,
	}
	b, _ := yaml.Marshal(kust)
	return os.WriteFile(filepath.Join(dir, "kustomization.yaml"), b, 0o644)
}

func writeObjects(file string, objs []*unstructured.Unstructured) error {
	var sb strings.Builder
	for _, o := range objs {
		b, err := yaml.Marshal(o.Object)
		if err != nil {
			return err
		}
		sb.WriteString("---\n")
		sb.Write(b)
	}
	return os.WriteFile(file, []byte(sb.String()), 0o644)
}

var clusterScopedKinds = map[string]bool{
	"Namespace": true, "CustomResourceDefinition": true, "ClusterRole": true, "ClusterRoleBinding": true,
	"StorageClass": true, "PersistentVolume": true, "IngressClass": true, "ClusterIssuer": true,
	"MutatingWebhookConfiguration": true, "ValidatingWebhookConfiguration": true, "APIService": true,
	"PriorityClass": true, "ClusterStore": true, "ClusterStack": true, "ClusterBuilder": true,
	"ClusterBuildpack": true, "ClusterLifecycle": true, "Bundle": true, "ValidatingAdmissionPolicy": true,
	"ValidatingAdmissionPolicyBinding": true, "RuntimeClass": true, "CSIDriver": true,
}

func isLikelyNamespaced(kind string) bool { return !clusterScopedKinds[kind] }

// ComponentStatus is the health of one component as seen by Status.
type ComponentStatus struct {
	Runlevel  string
	Name      string
	Ready     bool
	Detail    string
	AppliedAt string
	Version   string
}

// Status re-evaluates every wait condition with a short timeout and merges the
// result with the install record.
func (e *Engine) Status(ctx context.Context) ([]ComponentStatus, error) {
	if e.kube == nil {
		return nil, fmt.Errorf("no cluster connection")
	}
	record, _ := e.readRecord(ctx)
	var out []ComponentStatus
	for _, rl := range e.profile.Runlevels {
		for _, c := range e.selected(rl) {
			st := ComponentStatus{Runlevel: rl.Name, Name: c.Name, Ready: true}
			if rec, ok := record[c.Name]; ok {
				st.AppliedAt = rec.AppliedAt
				st.Version = rec.Version
			} else {
				st.Ready = false
				st.Detail = "not installed"
			}
			primary, waits := e.componentWaits(ctx, c)
			if st.Ready && primary && !e.controlPlaneClusterReady(ctx, c.Namespace) {
				st.Ready = false
				st.Detail = "cluster " + ControlPlaneCluster + " has no ready instance"
			}
			if st.Ready {
				for _, w := range waits {
					wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					err := e.applier.waitFor(wctx, w, c.Namespace)
					cancel()
					if err != nil {
						st.Ready = false
						st.Detail = w.String() + " not ready"
						break
					}
				}
			}
			out = append(out, st)
		}
	}
	return out, nil
}

// Remove deletes a component from the cluster: the Helm release, the
// rendered Kustomize objects and its install record entry. Used when an
// extension is disabled.
func (e *Engine) Remove(ctx context.Context, name string) error {
	c, ok := e.components[name]
	if !ok {
		return fmt.Errorf("unknown component %q", name)
	}
	start := time.Now()
	if c.Kustomize != nil {
		objs, err := e.renderComponent(c)
		if err != nil {
			return err
		}
		e.rep.Step(c.Name, fmt.Sprintf("deleting %d objects", len(objs)))
		if err := e.applier.deleteAll(ctx, objs, c.Namespace); err != nil {
			return err
		}
	}
	if c.Helm != nil {
		e.rep.Step(c.Name, "uninstalling Helm release "+c.Helm.Release)
		if err := e.helm.uninstall(c.Helm, c.Namespace, c.Timeout.Duration); err != nil {
			return err
		}
	}
	// Dropping the record key: apply an empty ConfigMap as this component's
	// field manager, so server-side apply removes the field it owned.
	cm := e.recordObject(map[string]interface{}{})
	if err := e.applier.applyOneAs(ctx, cm, e.SystemNamespace(), false, fieldManager+"-record-"+c.Name); err != nil {
		return err
	}
	e.rep.Done(c.Name, time.Since(start))
	return nil
}

// ComponentRecord is one entry of the install record ConfigMap.
type ComponentRecord struct {
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
	AppliedAt string `json:"appliedAt"`
}

func (e *Engine) record(ctx context.Context, c *Component) error {
	rec := ComponentRecord{Name: c.Name, AppliedAt: time.Now().UTC().Format(time.RFC3339)}
	if c.Helm != nil {
		rec.Version = c.Helm.Version
	}
	b, err := yaml.Marshal(rec)
	if err != nil {
		return err
	}
	cm := e.recordObject(map[string]interface{}{"component." + c.Name: string(b)})
	return e.applier.applyOneAs(ctx, cm, e.SystemNamespace(), false, fieldManager+"-record-"+c.Name)
}

func (e *Engine) recordProfile(ctx context.Context) error {
	vars, _ := yaml.Marshal(e.vars)
	overrides, _ := yaml.Marshal(e.overrides())
	cm := e.recordObject(map[string]interface{}{
		"profile":   e.profile.Name,
		"version":   e.opts.Version,
		"vars":      string(vars),
		"overrides": string(overrides),
		"updatedAt": time.Now().UTC().Format(time.RFC3339),
	})
	return e.applier.applyOneAs(ctx, cm, e.SystemNamespace(), false, fieldManager+"-record-profile")
}

// recordObject builds a partial ConfigMap for server-side apply. Each writer
// uses its own field manager (see record/recordProfile) and therefore owns
// only the keys it sets, so components do not clobber each other.
func (e *Engine) recordObject(data map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      InstallRecordName,
			"namespace": e.SystemNamespace(),
			"labels":    map[string]interface{}{"app.kubernetes.io/managed-by": fieldManager},
		},
		"data": data,
	}}
}

// readRecord returns the per-component records from the cluster.
func (e *Engine) readRecord(ctx context.Context) (map[string]ComponentRecord, error) {
	return ReadRecords(ctx, e.kube, e.SystemNamespace())
}

// ReadRecords returns the per-component install records keyed by name.
func ReadRecords(ctx context.Context, k *kube.Client, systemNS string) (map[string]ComponentRecord, error) {
	if systemNS == "" {
		systemNS = DefaultSystemNamespace
	}
	cm, err := k.Kube.CoreV1().ConfigMaps(systemNS).Get(ctx, InstallRecordName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	out := map[string]ComponentRecord{}
	for key, v := range cm.Data {
		if !strings.HasPrefix(key, "component.") {
			continue
		}
		var rec ComponentRecord
		if err := yaml.Unmarshal([]byte(v), &rec); err == nil {
			out[rec.Name] = rec
		}
	}
	return out, nil
}

// InstallInfo is the profile level part of the install record.
type InstallInfo struct {
	Profile string
	Version string
	Vars    map[string]string
	// Overrides are the variables the operator set explicitly (--set and
	// the flags that map to variables); `cluster init` carries them over
	// so a re-run does not need every flag again.
	Overrides map[string]string
	UpdatedAt string
	// Components the record lists as installed.
	Components []string
}

// overrides are the explicitly given variables worth carrying over: the
// ones that differ from what the profile would derive on its own.
func (e *Engine) overrides() map[string]string {
	out := map[string]string{}
	for k, v := range e.opts.Vars {
		switch k {
		case VarDomain, VarCluster, VarHTTPPort, VarHTTPSPort, VarFrontDoor, VarLocalDNS:
			continue // seeded from their own flags
		case VarServerImage:
			continue // follows the CLI version; a development image is for one run
		case VarUIImage:
			// An image holding only the applications is for the server it
			// was set with (RFC-0080): the next server release carries
			// those applications itself, and a run that does not name a
			// UI image goes back to the ones built into the server.
			continue
		}
		if _, known := e.profile.Vars[k]; !known {
			continue // derived at render time, not a setting
		}
		if e.profile.Vars[k] == v {
			continue
		}
		out[k] = v
	}
	return out
}

// ReadInstallInfo reads the profile level record, or an error when the
// cluster was never initialised.
func ReadInstallInfo(ctx context.Context, k *kube.Client, systemNS string) (*InstallInfo, error) {
	if systemNS == "" {
		systemNS = DefaultSystemNamespace
	}
	cm, err := k.Kube.CoreV1().ConfigMaps(systemNS).Get(ctx, InstallRecordName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	info := &InstallInfo{Profile: cm.Data["profile"], Version: cm.Data["version"], UpdatedAt: cm.Data["updatedAt"]}
	_ = yaml.Unmarshal([]byte(cm.Data["vars"]), &info.Vars)
	_ = yaml.Unmarshal([]byte(cm.Data["overrides"]), &info.Overrides)
	for key := range cm.Data {
		if name, ok := strings.CutPrefix(key, "component."); ok {
			info.Components = append(info.Components, name)
		}
	}
	sort.Strings(info.Components)
	return info, nil
}

// RemoveRetired removes the components the profile retired from a cluster
// whose install record still has them, after a full apply; a run limited
// with --only leaves them alone. It returns the names removed.
func (e *Engine) RemoveRetired(ctx context.Context) ([]string, error) {
	if len(e.opts.Only) > 0 || len(e.profile.Retired) == 0 {
		return nil, nil
	}
	info, err := ReadInstallInfo(ctx, e.kube, e.SystemNamespace())
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var removed []string
	for _, name := range retiredToRemove(e.profile.Retired, info.Components) {
		e.rep.Step(name, "retired on the "+e.profile.Name+" profile: removing")
		if err := e.Remove(ctx, name); err != nil {
			return removed, fmt.Errorf("remove retired %s: %w", name, err)
		}
		removed = append(removed, name)
	}
	return removed, nil
}

// retiredToRemove is the retired components the record still lists.
func retiredToRemove(retired, recorded []string) []string {
	var out []string
	for _, name := range retired {
		if slices.Contains(recorded, name) {
			out = append(out, name)
		}
	}
	return out
}

// logReporter is the default Reporter.
type logReporter struct{ log *slog.Logger }

func (r *logReporter) Runlevel(name string, comps []string) {
	r.log.Info("runlevel", "name", name, "components", strings.Join(comps, ","))
}
func (r *logReporter) Step(c, msg string) { r.log.Info(msg, "component", c) }
func (r *logReporter) Done(c string, took time.Duration) {
	r.log.Info("done", "component", c, "took", took.Round(time.Second))
}
func (r *logReporter) Failed(c string, err error) { r.log.Error("failed", "component", c, "err", err) }
