package install

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// Platform namespaces that serve no project (shpyrd-spec-014). What runs
// there answers the platform, and refuses the pods of projects.

// platformDoorsPolicy is the NetworkPolicy in each of those namespaces.
const platformDoorsPolicy = "shpyrd-platform"

// platformDoors are the namespaces, each with the ports the Kubernetes API
// calls (admission webhooks, aggregated APIs). Those stay open to anyone:
// where pods and the API's own addresses share a range (the AWS VPC CNI)
// no rule by address tells them apart.
var platformDoors = map[string][]int32{
	"cert-manager": {10250, 6443}, // cert-manager's webhook; trust-manager's and the DNS-01 solver's
	"keda":         {9443, 6443},  // the admission webhook; the external metrics API
	"monitoring":   {10250},       // the Prometheus operator's webhook
	"opencost":     nil,
}

// platformDoor is the policy of a namespace, nil when it has none or the
// pods' range is not known.
func platformDoor(namespace string, vars map[string]string) (*unstructured.Unstructured, error) {
	open, ok := platformDoors[namespace]
	if !ok || vars[VarPodCIDR] == "" {
		return nil, nil
	}
	np := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: platformDoorsPolicy, Namespace: namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": fieldManager}},
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{
				// Every namespace that is not a project's.
				{NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "shpyrd.io/project", Operator: metav1.LabelSelectorOpDoesNotExist}}}},
				// Callers that are not pods: nodes (probes) and the
				// Kubernetes API.
				{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{vars[VarPodCIDR]}}},
			}}},
		},
	}
	if len(open) > 0 {
		rule := networkingv1.NetworkPolicyIngressRule{}
		for _, port := range open {
			rule.Ports = append(rule.Ports, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(port))})
		}
		np.Spec.Ingress = append(np.Spec.Ingress, rule)
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(np)
	if err != nil {
		return nil, fmt.Errorf("network policy of %s: %w", namespace, err)
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

// BlockedCIDRs are the ranges a VarBlockedCIDRs names.
func BlockedCIDRs(list string) []string {
	return strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' })
}

// checkBlockedCIDRs refuses what a network policy would not take, and a
// range that is everything.
func checkBlockedCIDRs(list string) error {
	for _, c := range BlockedCIDRs(list) {
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() || p.Bits() == 0 || p.Masked() != p {
			return fmt.Errorf("%s: %q is not a range of IPv4 addresses like 10.0.1.0/24", VarBlockedCIDRs, c)
		}
	}
	return nil
}

// closePlatformDoor writes the policy of a component's namespace, which
// exists by then.
func (e *Engine) closePlatformDoor(ctx context.Context, namespace string) error {
	np, err := platformDoor(namespace, e.vars)
	if err != nil || np == nil {
		return err
	}
	if err := e.applier.applyOne(ctx, np, namespace, false); err != nil {
		return fmt.Errorf("network policy of %s: %w", namespace, err)
	}
	return nil
}
