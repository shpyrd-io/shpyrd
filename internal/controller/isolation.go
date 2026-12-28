package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/project"
)

// Project isolation (RFC-0008): a NetworkPolicy per project namespace and
// Pod Security Standard labels. Ingress is allowed from the project's own
// pods and from platform namespaces (anything that is not a project: the
// ingress controller for the URL, monitoring for metrics, operators such as
// CloudNativePG managing the project's databases); other projects are
// refused. Egress may reach the project's pods, platform namespaces (DNS,
// the registry) and the internet; when the pod CIDR is known, pods of other
// projects are excluded from the internet rule too, and so is any range the
// operator names (shpyrd-spec-014).

// IsolationPolicyName is the NetworkPolicy in every project namespace.
const IsolationPolicyName = "shpyrd-isolation"

// linkLocalCIDR holds the cloud providers' instance metadata endpoints.
const linkLocalCIDR = "169.254.0.0/16"

// Pod Security Standards are applied in warn and audit mode: the app
// containers are hardened by the controller, build pods (BuildKit) need
// exemptions an enforcing mode would not give.
var podSecurityLabels = map[string]string{
	"pod-security.kubernetes.io/warn":  "restricted",
	"pod-security.kubernetes.io/audit": "restricted",
}

// ensureNamespaceLabels marks the namespace as this project and applies the
// pod security labels; older namespaces were created without them.
func (r *AppReconciler) ensureNamespaceLabels(ctx context.Context, app *shpyrdv1.App) error {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: app.Namespace}, ns); err != nil {
		return client.IgnoreNotFound(err)
	}
	if ns.Labels[shpyrdv1.LabelManagedBy] != "shpyrd" {
		return nil
	}
	// The workspace label too: a namespace without it would look like the
	// implicit workspace's. Identity labels (RFC-0076) are what selectors
	// match on; the slug labels are for people reading kubectl.
	want := map[string]string{shpyrdv1.LabelProject: project.SlugOf(app), shpyrdv1.LabelWorkspace: workspaceOf(app)}
	for k, v := range namespaceIdentityLabels(app) {
		want[k] = v
	}
	for k, v := range podSecurityLabels {
		want[k] = v
	}
	changed := false
	for k, v := range want {
		if ns.Labels[k] != v {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	patch := client.MergeFrom(ns.DeepCopy())
	ns.Labels = mergeMaps(ns.Labels, want)
	return r.Patch(ctx, ns, patch)
}

// reconcileIsolation keeps the project's NetworkPolicy in place. The policy
// admits the project's own pods, platform namespaces and the callers listed
// in spec.allow (RFC-0033 phase 5); everything else is refused.
func (r *AppReconciler) reconcileIsolation(ctx context.Context, app *shpyrdv1.App) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: IsolationPolicyName, Namespace: app.Namespace}}
	resolve := func(slug string) string { return r.projectIDBySlug(ctx, app, slug) }
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = mergeMaps(np.Labels, map[string]string{shpyrdv1.LabelManagedBy: "shpyrd"})
		np.Spec = r.Config.isolationPolicyFor(app, resolve)
		return nil
	})
	if err != nil {
		return fmt.Errorf("network policy: %w", err)
	}
	return nil
}

// isolationPolicyFor is the spec applied to app's project namespace; it
// extends the base policy with the caller entries from spec.allow.
//
// The gate is the callee's ingress: only the projects it lists may reach
// it. For their packets to leave, the caller's egress must admit the
// callee's pods, and the caller cannot know who lists it, so every project
// may send to the pods of its own workspace's projects: the ingress side
// decides, and no packet crosses a workspace. Kubernetes evaluates egress
// on the pod address a Service resolves to, which is why the internet block
// (which excludes the pod CIDR) does not cover this.
//
// Selectors match identity labels (RFC-0076) when the peers carry them:
// the workspace by id, a listed project by id, resolved from the slug the
// allow entry names. A peer without an id yet (a legacy project the
// controller has not visited) is matched by its slug labels until it has.
func (c Config) isolationPolicyFor(app *shpyrdv1.App, resolve func(slug string) string) networkingv1.NetworkPolicySpec {
	spec := c.isolationPolicy()
	ws := workspaceOf(app)
	wsSelector := map[string]string{shpyrdv1.LabelWorkspace: ws}
	if wsID := app.Labels[shpyrdv1.LabelWorkspaceID]; wsID != "" {
		wsSelector = map[string]string{shpyrdv1.LabelWorkspaceID: wsID}
	}
	spec.Egress[0].To = append(spec.Egress[0].To, networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: wsSelector},
		PodSelector:       &metav1.LabelSelector{},
	})
	for _, e := range app.EffectiveAllow() {
		var peer networkingv1.NetworkPolicyPeer
		switch {
		case e.Project != "":
			// Any pod in that project's namespace, in this workspace: two
			// workspaces may both have a project of that name.
			match := map[string]string{shpyrdv1.LabelProject: e.Project, shpyrdv1.LabelWorkspace: ws}
			if resolve != nil {
				if id := resolve(e.Project); id != "" {
					match = map[string]string{shpyrdv1.LabelProjectID: id}
				}
			}
			peer = networkingv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: match},
				PodSelector:       &metav1.LabelSelector{},
			}
		case e.Platform == "actions" || e.Platform == "mcp":
			// The shpyrd server pod, which runs both (RFC-0067/0032).
			peer = networkingv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: shpyrdv1.LabelProject, Operator: metav1.LabelSelectorOpDoesNotExist}}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "shpyrd-server"}},
			}
		default:
			continue
		}
		spec.Ingress[0].From = append(spec.Ingress[0].From, peer)
	}
	return spec
}

// isolationPolicy is the base spec (no allow list).
func (c Config) isolationPolicy() networkingv1.NetworkPolicySpec {
	samePods := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	// Platform namespaces: anything that is not a project.
	nonProject := networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: shpyrdv1.LabelProject, Operator: metav1.LabelSelectorOpDoesNotExist}},
	}}
	spec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{samePods, nonProject}}},
	}
	// Egress: own pods, platform namespaces and the internet; never other
	// projects' pods, and never the cloud instance metadata service
	// (169.254.169.254 and friends), through which a pod could borrow the
	// node's cloud identity (RFC-0035).
	internet := networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{linkLocalCIDR}}}
	if c.PodCIDR != "" {
		internet.IPBlock.Except = append(internet.IPBlock.Except, c.PodCIDR)
	}
	internet.IPBlock.Except = append(internet.IPBlock.Except, c.BlockedCIDRs...)
	spec.Egress = []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{samePods, nonProject, internet}}}
	return spec
}
