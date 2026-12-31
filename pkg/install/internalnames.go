package install

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

// Internal names (#311): http://<project>.internal between the projects of
// a workspace. Every *.internal name resolves, inside the cluster, to the
// internal front door; the front door and the server decide who may call
// whom. The names come from CoreDNS: a server block for the zone, which the
// hook writes before the server is applied and rewrites when the front
// door's address changes.
//
// Where the block goes depends on who owns the Corefile. A managed service
// (OKE, AKS) and k3s write the Corefile themselves, and put it back as it was
// whenever they like: a block added there disappears, and every internal name
// with it, until the next apply. Their Corefile imports custom/*.server, the
// files of the coredns-custom ConfigMap, which they leave to the cluster's
// operator; the block goes there. Elsewhere it is kept in the Corefile,
// between two marks. It is never in both: CoreDNS refuses to start with a
// zone defined twice.

// InternalNamesZone is the DNS zone of internal names.
const InternalNamesZone = "internal"

// VarInternalNamesIngressClass is the ingress class of the Ingress that
// catches the bare names, *.internal: the internal controller's where there
// is one, the external's otherwise (derived).
const VarInternalNamesIngressClass = "SHPYRD_INTERNAL_NAMES_INGRESS_CLASS"

const (
	internalNamesBegin = "# shpyrd internal names (begin): <project>.internal resolves to the internal front door; the platform decides who may call whom. Managed by `shpyrd cluster apply`."
	internalNamesEnd   = "# shpyrd internal names (end)"
	// corednsCustomConfigMap holds the server blocks a Corefile imports;
	// internalNamesCustomKey is ours among them.
	corednsCustomConfigMap = "coredns-custom"
	internalNamesCustomKey = "shpyrd-internal-names.server"
)

// importsCustomServers matches the Corefile line that brings in the
// ConfigMap's server blocks: relative on OKE and AKS, absolute on k3s.
var importsCustomServers = regexp.MustCompile(`(?m)^[ \t]*import[ \t]+(/etc/coredns/)?custom/\*\.server[ \t]*(#.*)?$`)

// internalNamesBlock is the Corefile server block for the zone. Only the
// names the platform gives out are answered: <project>.internal and
// <project>.<workspace>.internal, every A query with the front door's
// address, every other query empty (not an error, so a resolver asking for
// AAAA first goes on to A). Anything else under .internal goes upstream, as
// it would without the block. The zone must not claim more: a resolver
// appends its search domains before trying a name as it is, and a node on
// AWS or GCP has one that ends in .internal (us-west-2.compute.internal,
// google.internal), so go.dev became go.dev.us-west-2.compute.internal,
// which an answer-everything template sent to the front door.
func internalNamesBlock(ip string) string {
	soa := fmt.Sprintf("        authority \"%s. 60 IN SOA ns.%s. hostmaster.%s. 1 7200 3600 1209600 60\"", InternalNamesZone, InternalNamesZone, InternalNamesZone)
	match := "        match \"^[^.]+\\.([^.]+\\.)?" + InternalNamesZone + "\\.$\""
	return strings.Join([]string{
		internalNamesBegin,
		InternalNamesZone + ":53 {",
		"    errors",
		"    template IN A " + InternalNamesZone + " {",
		match,
		fmt.Sprintf("        answer \"{{ .Name }} 60 IN A %s\"", ip),
		"        fallthrough",
		"    }",
		"    template IN ANY " + InternalNamesZone + " {",
		match,
		"        rcode NOERROR",
		soa,
		"        fallthrough",
		"    }",
		"    forward . /etc/resolv.conf",
		"}",
		internalNamesEnd,
	}, "\n")
}

// WithInternalNames returns the Corefile with the zone's block answering
// ip: replaced where one is, appended otherwise. The rest of the file is
// left as it was.
func WithInternalNames(corefile, ip string) string {
	block := internalNamesBlock(ip)
	if b := strings.Index(corefile, internalNamesBegin); b >= 0 {
		if e := strings.Index(corefile[b:], internalNamesEnd); e >= 0 {
			return corefile[:b] + block + corefile[b+e+len(internalNamesEnd):]
		}
	}
	return strings.TrimRight(corefile, "\n") + "\n" + block + "\n"
}

// withoutInternalNames returns the Corefile without the zone's block, and
// otherwise as it was.
func withoutInternalNames(corefile string) string {
	b := strings.Index(corefile, internalNamesBegin)
	if b < 0 {
		return corefile
	}
	e := strings.Index(corefile[b:], internalNamesEnd)
	if e < 0 {
		return corefile
	}
	return corefile[:b] + strings.TrimPrefix(corefile[b+e+len(internalNamesEnd):], "\n")
}

// internalNamesDoorIP is the cluster address the names resolve to: the
// internal ingress controller's Service, or the external's on a cluster
// with one front door.
func (e *Engine) internalNamesDoorIP(ctx context.Context) (string, error) {
	for _, svc := range []struct{ ns, name string }{{"ingress-nginx-internal", "ingress-nginx-internal-controller"}, {"ingress-nginx", "ingress-nginx-controller"}} {
		s, err := e.kube.Kube.CoreV1().Services(svc.ns).Get(ctx, svc.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if s.Spec.ClusterIP != "" && s.Spec.ClusterIP != "None" {
			return s.Spec.ClusterIP, nil
		}
	}
	return "", nil
}

// internalNamesDNSHook writes the zone into CoreDNS's configuration. A
// cluster whose DNS is not CoreDNS in kube-system is told what to resolve
// instead; the names then wait for the operator, nothing else does.
func internalNamesDNSHook(ctx context.Context, e *Engine, c *Component) error {
	ip, err := e.internalNamesDoorIP(ctx)
	if err != nil {
		return fmt.Errorf("internal names: %w", err)
	}
	if ip == "" {
		e.rep.Step(c.Name, "internal names: no ingress controller Service yet; *.internal resolves after the next apply")
		return nil
	}
	maps := e.kube.Kube.CoreV1().ConfigMaps("kube-system")
	var custom, found, changed bool
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := maps.Get(ctx, "coredns", metav1.GetOptions{})
		if err != nil {
			return err
		}
		corefile, ok := cm.Data["Corefile"]
		if found = ok; !ok {
			return nil
		}
		custom = importsCustomServers.MatchString(corefile)
		updated := WithInternalNames(corefile, ip)
		if custom {
			// Out of the Corefile before it goes into the custom file: if the
			// second write fails, the names are missing until the next apply,
			// while a zone in both would keep CoreDNS from starting.
			updated = withoutInternalNames(corefile)
		}
		if changed = updated != corefile; !changed {
			return nil
		}
		cm.Data["Corefile"] = updated
		_, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
	if apierrors.IsNotFound(err) {
		e.rep.Step(c.Name, fmt.Sprintf("internal names: no coredns ConfigMap in kube-system; make *.%s resolve to %s in the cluster's DNS for projects to call each other by name", InternalNamesZone, ip))
		return nil
	}
	if err != nil {
		return fmt.Errorf("internal names: writing the Corefile: %w", err)
	}
	if !found {
		e.rep.Step(c.Name, fmt.Sprintf("internal names: the coredns ConfigMap holds no Corefile; make *.%s resolve to %s in the cluster's DNS", InternalNamesZone, ip))
		return nil
	}
	if custom {
		wrote, err := e.writeCustomInternalNames(ctx, ip)
		if err != nil {
			return fmt.Errorf("internal names: writing %s: %w", corednsCustomConfigMap, err)
		}
		changed = changed || wrote
	}
	if changed {
		e.rep.Step(c.Name, fmt.Sprintf("internal names: *.%s resolves to the front door at %s", InternalNamesZone, ip))
	}
	return nil
}

// writeCustomInternalNames puts the zone's block in the coredns-custom
// ConfigMap, made when it is not there, and leaves its other entries alone.
// It reports whether anything changed.
func (e *Engine) writeCustomInternalNames(ctx context.Context, ip string) (bool, error) {
	maps := e.kube.Kube.CoreV1().ConfigMaps("kube-system")
	block := internalNamesBlock(ip) + "\n"
	changed := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := maps.Get(ctx, corednsCustomConfigMap, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = maps.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: corednsCustomConfigMap, Namespace: "kube-system"},
				Data:       map[string]string{internalNamesCustomKey: block},
			}, metav1.CreateOptions{})
			changed = err == nil
			return err
		}
		if err != nil {
			return err
		}
		if cm.Data[internalNamesCustomKey] == block {
			return nil
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[internalNamesCustomKey] = block
		_, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
		changed = err == nil
		return err
	})
	return changed, err
}
