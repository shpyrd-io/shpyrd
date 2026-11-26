package api

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/internal/controller"
)

// The chart table for a project's Metrics tab. Kept apart from the handler
// because RFC-0027 multiplies the query variants (by process or instance, an
// aggregation, percentage or absolute) and the table is worth keeping
// declarative rather than branching inside the handler.

// processLabel is the kube_pod_labels label the queries join in and the
// handler reads a series' process off. It is the only place a series' process
// comes from: the display name is not a source of truth, since a replaced
// instance's name no longer carries one.
const processLabel = "label_shpyrd_io_process"

// metricsOptions are the request's shaping parameters. The table reads them so
// the handler does not have to branch per chart.
type metricsOptions struct {
	Mode     string // percent (default) or total
	By       string // process (default) or instance
	Process  string // one process type, or "" for all
	Replaced bool   // include instances that no longer exist
	Agg      string // none (default), sum, avg or max — collapses by=instance series
}

// absolute reports whether this chart is expressed in its own units rather
// than as a proportion of an allocation.
func (o metricsOptions) absolute() bool { return o.Mode == "total" }

// byInstance reports whether the charts break a process down into its running
// instances rather than summing them.
func (o metricsOptions) byInstance() bool { return o.By == "instance" }

// chartQueries defines the app dashboard, modelled on what Heroku, Fly,
// Render and Railway show: throughput by status class, response time
// percentiles, instance count, CPU and memory per process type, network.
//
// hosts are the ingress hosts the throughput and response time charts select
// (see appMetrics for which hosts those are).
func chartQueries(app *shpyrdv1.App, hosts []string, opts metricsOptions) []chartQuery {
	hostMatcher := `"` + hostRegex(hosts) + `"`
	ns := app.Namespace
	name := app.Name
	containers := fmt.Sprintf(`namespace=%q,container!="",container!="POD"`, ns)
	stripApp := func(s string) string { return strings.TrimPrefix(s, name+"-") }

	// The process label comes along so a series can be traced back to its
	// allocation; grouping by pod collapses several containers into one
	// instance.
	group := processLabel
	seriesLabel := processLabel
	if opts.byInstance() {
		group = "pod, " + processLabel
		seriesLabel = "pod"
	}
	// A build pod carries shpyrd.io/app but no shpyrd.io/process, so a join
	// keyed on the app label alone pulls the builder's CPU and memory into the
	// app's charts, where the empty process label reaches the legend as a
	// phantom "all" series (issue #12). Requiring the process label to be
	// there keeps the charts to the app's own processes. Naming one process
	// requires it too, so that case needs nothing further.
	//
	// The label's presence is the only discriminator available: the
	// kube-state-metrics allowlist exposes shpyrd.io/app and
	// shpyrd.io/process and nothing else, so shpyrd.io/build never reaches
	// Prometheus (deploy/components/monitoring/values.yaml).
	procFilter := `,` + processLabel + `!=""`
	if opts.Process != "" {
		procFilter = fmt.Sprintf(`,%s=%q`, processLabel, opts.Process)
	}
	podLabels := fmt.Sprintf(`kube_pod_labels{namespace=%q,label_shpyrd_io_app=%q%s}`, ns, name, procFilter)

	// Network is counted for the whole namespace, which is this project and
	// nothing else, so the unjoined sum remains the cheapest way to ask the
	// default question. Naming one process or splitting by instance needs the
	// pod labels joined in, which is also what narrows the sum.
	netQuery := func(metric string) string {
		if !opts.byInstance() && opts.Process == "" {
			return fmt.Sprintf(`sum(rate(%s{namespace=%q}[2m]))`, metric, ns)
		}
		return fmt.Sprintf(`sum by (%s) (rate(%s{namespace=%q}[2m]) * on (namespace, pod) group_left (label_shpyrd_io_process) %s)`, group, metric, ns, podLabels)
	}

	// Percentages are of the instance size: its CPU is the container's
	// limit (a shared size only requests a share of it), its memory the
	// request (equal to the limit).
	cpuQuery := fmt.Sprintf(`sum by (%s) (rate(container_cpu_usage_seconds_total{%s}[2m]) * on (namespace, pod) group_left (label_shpyrd_io_process) %s)`, group, containers, podLabels)
	cpuUnit := "cores"
	if !opts.absolute() {
		cpuQuery = fmt.Sprintf(`100 * %s / sum by (%s) (kube_pod_container_resource_limits{%s,resource="cpu"} * on (namespace, pod) group_left (label_shpyrd_io_process) %s)`, cpuQuery, group, containers, podLabels)
		cpuUnit = "%"
	}

	memQuery := fmt.Sprintf(`sum by (%s) (container_memory_working_set_bytes{%s} * on (namespace, pod) group_left (label_shpyrd_io_process) %s)`, group, containers, podLabels)
	memUnit := "bytes"
	if !opts.absolute() {
		memQuery = fmt.Sprintf(`100 * %s / sum by (%s) (kube_pod_container_resource_requests{%s,resource="memory"} * on (namespace, pod) group_left (label_shpyrd_io_process) %s)`, memQuery, group, containers, podLabels)
		memUnit = "%"
	}

	return []chartQuery{
		{
			Chart:    Chart{ID: "throughput", Title: "Throughput", Unit: "rps", Kind: "stacked"},
			Query:    fmt.Sprintf(`sum by (class) (label_replace(rate(nginx_ingress_controller_requests{host=~%s}[2m]), "class", "${1}xx", "status", "(.).."))`, hostMatcher),
			LabelKey: "class",
		},
		{
			Chart: Chart{ID: "latency", Title: "Response time", Unit: "ms", Kind: "line"},
			Fixed: map[string]string{
				"p50": fmt.Sprintf(`histogram_quantile(0.50, sum by (le) (rate(nginx_ingress_controller_request_duration_seconds_bucket{host=~%s}[5m]))) * 1000`, hostMatcher),
				"p95": fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(nginx_ingress_controller_request_duration_seconds_bucket{host=~%s}[5m]))) * 1000`, hostMatcher),
				"p99": fmt.Sprintf(`histogram_quantile(0.99, sum by (le) (rate(nginx_ingress_controller_request_duration_seconds_bucket{host=~%s}[5m]))) * 1000`, hostMatcher),
			},
		},
		{
			// Deployments are named "<app>-<process>", which is what stripApp
			// relies on to name a series, so the process is already in the
			// label the query groups by — a filter here just narrows down to
			// the one deployment rather than needing a join. That is also why
			// this chart was missed when the process filter was scoped to
			// "charts which carry a pod": it identifies a process by
			// deployment name, not by a pod label, so the pod-based test for
			// what to filter didn't catch it. instanceCapable stays false: a
			// replica count is a single number, with nothing to break down per
			// instance.
			Chart:    Chart{ID: "instances", Title: "Instances", Unit: "count", Kind: "step"},
			Query:    instancesQuery(ns, controller.WorkloadName(app, opts.Process), opts.Process),
			LabelKey: "deployment",
			nameMap:  stripApp,
		},
		{
			// Usage as a percentage of the process allocation (the CPU of
			// the instance size, the container's limit), averaged over its
			// instances. In total mode it is raw cores instead, which is
			// also what it falls back to when no limits exist.
			Chart:        Chart{ID: "cpu", Title: "CPU", Unit: cpuUnit, Kind: "line", InstanceCapable: true},
			Query:        cpuQuery,
			LabelKey:     seriesLabel,
			Fallback:     fmt.Sprintf(`sum(rate(container_cpu_usage_seconds_total{%s}[2m]))`, containers),
			FallbackName: "all",
			FallbackUnit: "cores",
		},
		{
			Chart:        Chart{ID: "memory", Title: "Memory", Unit: memUnit, Kind: "line", InstanceCapable: true},
			Query:        memQuery,
			LabelKey:     seriesLabel,
			Fallback:     fmt.Sprintf(`sum(container_memory_working_set_bytes{%s})`, containers),
			FallbackName: "all",
			FallbackUnit: "bytes",
		},
		{
			Chart: Chart{ID: "network", Title: "Network", Unit: "bytes/s", Kind: "line", InstanceCapable: true},
			// One chart, two directions: with instances the direction rides in
			// the series name so the chart set stays the same shape.
			Fixed: map[string]string{
				"in":  netQuery("container_network_receive_bytes_total"),
				"out": netQuery("container_network_transmit_bytes_total"),
			},
		},
	}
}

// instancesQuery builds the instances chart's query, constrained to one
// deployment when a process is selected.
//
// process is an unvalidated query parameter (Review Focus 3 rules out
// validating it against the App's declared processes, since a process still
// present in the metric data but no longer declared must keep appearing), so
// it goes through %q exactly like procFilter above rather than a raw %s — a
// crafted value must stay inside the string literal it is placed in, not
// close the selector and add a second matcher of its own.
func instancesQuery(ns, deployment, process string) string {
	if process == "" {
		return fmt.Sprintf(`sum by (deployment) (kube_deployment_status_replicas_available{namespace=%q})`, ns)
	}
	return fmt.Sprintf(`sum by (deployment) (kube_deployment_status_replicas_available{namespace=%q,deployment=%q})`, ns, deployment)
}

// appHosts are the ingress hosts an app lists before any is judged: its
// custom domains, or the host of its own address when it has none.
func appHosts(app *shpyrdv1.App) []string {
	if len(app.Spec.Domains) > 0 {
		return app.Spec.Domains
	}
	return statusHosts(app)
}

// statusHosts is the host of status.url, with scheme, port and path removed.
func statusHosts(app *shpyrdv1.App) []string {
	if app.Status.URL == "" {
		return nil
	}
	h := strings.TrimPrefix(app.Status.URL, "https://")
	if i := strings.IndexAny(h, ":/"); i >= 0 {
		h = h[:i]
	}
	return []string{h}
}

// hostRegex builds the inside of the double-quoted PromQL string literal of a
// host=~ matcher for hosts: the escaped text of a regular expression that
// matches each host literally and nothing else (Prometheus anchors it). Hosts
// are compared in canonical form, so the same host is written once. With no
// host the expression matches no host.
//
// Every metacharacter is escaped by regexp.QuoteMeta first, so a host is only
// ever a literal in the expression, and the result is then escaped for the
// string literal by strconv.Quote, so whatever a host holds stays inside it.
func hostRegex(hosts []string) string {
	quoted := make([]string, 0, len(hosts))
	seen := map[string]bool{}
	for _, h := range hosts {
		h = canonicalHost(h)
		if seen[h] {
			continue
		}
		seen[h] = true
		// RE2 only takes valid UTF-8.
		quoted = append(quoted, regexp.QuoteMeta(strings.ToValidUTF8(h, "\uFFFD")))
	}
	if len(quoted) == 0 {
		return "^$"
	}
	lit := strconv.Quote(strings.Join(quoted, "|"))
	return lit[1 : len(lit)-1]
}
