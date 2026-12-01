package api

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
)

// Values placed in a query are escaped for the place they go in: a host
// value or a name never changes how many matchers a query has or what the
// rest of it says.

// hostMatcherOf cuts the one host=~ matcher out of q: the query with the
// matcher's value removed, and the value as written (a quoted string).
func hostMatcherOf(t *testing.T, q string) (rest, literal string) {
	t.Helper()
	if n := strings.Count(q, "host=~"); n != 1 {
		t.Fatalf("%d host=~ matchers in %q, want 1", n, q)
	}
	i := strings.Index(q, "host=~") + len("host=~")
	lit, err := strconv.QuotedPrefix(q[i:])
	if err != nil {
		t.Fatalf("the matcher value is not a string literal in %q: %v", q, err)
	}
	return q[:i] + q[i+len(lit):], lit
}

// ingressQueriesFor are the throughput and response time queries for hosts.
func ingressQueriesFor(app *shpyrdv1.App, hosts []string) []string {
	var out []string
	for _, cq := range chartQueries(app, hosts, metricsOptions{}) {
		if cq.Chart.ID != "throughput" && cq.Chart.ID != "latency" {
			continue
		}
		if cq.Query != "" {
			out = append(out, cq.Query)
		}
		for _, name := range []string{"p50", "p95", "p99"} {
			if q, ok := cq.Fixed[name]; ok {
				out = append(out, q)
			}
		}
	}
	return out
}

func TestMetricsHostValueKeepsTheQueryShape(t *testing.T) {
	app := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}}
	baseline := ingressQueriesFor(app, []string{"plain.example.test"})
	if len(baseline) != 4 {
		t.Fatalf("baseline has %d ingress queries, want 4", len(baseline))
	}
	var baseRests []string
	for _, q := range baseline {
		rest, _ := hostMatcherOf(t, q)
		baseRests = append(baseRests, rest)
	}

	cases := []struct {
		name, host, near string
	}{
		{"double quote", `a"b.example.test`, `a"bX.example.test`},
		{"quote and matcher", `a",namespace="x.example.test`, `a`},
		{"backslash", `a\b.example.test`, `aXb.example.test`},
		{"trailing backslash", `a.example.test\`, `a.example.test`},
		{"newline", "a\nb.example.test", "aXb.example.test"},
		{"braces", `a{b}.example.test`, `a.example.test`},
		{"closing brace and selector", `a"}) or vector(1) #`, `a`},
		{"pipe", `a|b`, `a`},
		{"dot", `a.example.test`, `aXexample.test`},
		{"star", `a*.example.test`, `aaa.example.test`},
		{"parentheses", `(a).example.test`, `a.example.test`},
		{"bracket", `a[b].example.test`, `ab.example.test`},
		{"dollar", `a$.example.test`, `a.example.test`},
		{"caret", `^a.example.test`, `a.example.test`},
		{"plus and question mark", `a+b?.example.test`, `aab.example.test`},
		{"non-ASCII", `é.example.test`, `e.example.test`},
		{"empty", ``, `x`},
		{"upper case and trailing dot", `A.Example.Test.`, `aXexample.test`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i, q := range ingressQueriesFor(app, []string{tc.host}) {
				rest, lit := hostMatcherOf(t, q)
				if rest != baseRests[i] {
					t.Errorf("the query changed shape:\n got  %s\n want %s", rest, baseRests[i])
				}
				expr, err := strconv.Unquote(lit)
				if err != nil {
					t.Fatalf("the matcher value %s is not a string literal: %v", lit, err)
				}
				// Prometheus anchors a matcher.
				re, err := regexp.Compile("^(?:" + expr + ")$")
				if err != nil {
					t.Fatalf("the matcher value %q is not a regular expression: %v", expr, err)
				}
				want := canonicalHost(tc.host)
				if !re.MatchString(want) {
					t.Errorf("%q does not match its own host %q", expr, want)
				}
				if re.MatchString(tc.near) {
					t.Errorf("%q matches the near neighbour %q", expr, tc.near)
				}
			}
		})
	}
}

func TestMetricsHostValueWithInvalidUTF8StaysInOneLiteral(t *testing.T) {
	app := &shpyrdv1.App{}
	baseline, _ := hostMatcherOf(t, ingressQueriesFor(app, []string{"plain.example.test"})[0])
	rest, lit := hostMatcherOf(t, ingressQueriesFor(app, []string{"a\xff\xfe.example.test"})[0])
	if rest != baseline {
		t.Errorf("the query changed shape: %s", rest)
	}
	expr, err := strconv.Unquote(lit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := regexp.Compile("^(?:" + expr + ")$"); err != nil {
		t.Errorf("%q does not compile: %v", expr, err)
	}
}

func TestMetricsSeveralHostsMatchEachAndNothingElse(t *testing.T) {
	app := &shpyrdv1.App{}
	_, lit := hostMatcherOf(t, ingressQueriesFor(app, []string{"a.example.test", "B.example.test.", "a.example.test"})[0])
	expr, err := strconv.Unquote(lit)
	if err != nil {
		t.Fatal(err)
	}
	if expr != `a\.example\.test|b\.example\.test` {
		t.Errorf("matcher = %q, want each host once, in canonical form", expr)
	}
	re := regexp.MustCompile("^(?:" + expr + ")$")
	for host, want := range map[string]bool{"a.example.test": true, "b.example.test": true, "aXexample.test": false, "c.example.test": false, "a.example.test.evil": false} {
		if re.MatchString(host) != want {
			t.Errorf("matches %q = %v, want %v", host, !want, want)
		}
	}
}

// With no host to chart the matcher matches no host, and the query is as
// well formed as any other.
func TestMetricsNoHostsMatchNoHost(t *testing.T) {
	app := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}}
	baseline, _ := hostMatcherOf(t, ingressQueriesFor(app, []string{"plain.example.test"})[0])
	for _, hosts := range [][]string{nil, {}} {
		queries := ingressQueriesFor(app, hosts)
		if len(queries) != 4 {
			t.Fatalf("%d ingress queries, want 4", len(queries))
		}
		for _, q := range queries {
			rest, lit := hostMatcherOf(t, q)
			if lit != `"^$"` {
				t.Errorf("matcher value = %s, want one that matches no host", lit)
			}
			if i := strings.Index(rest, "host=~"); i < 0 || baseline == "" {
				t.Errorf("malformed query %q", q)
			}
		}
	}
	if got := hostRegex(nil); got != "^$" {
		t.Errorf("hostRegex(nil) = %q", got)
	}
}

// operatorsOutsideStrings counts the label matchers of a query (each has one
// =) and its namespace matchers, reading string literals whole, and fails on
// a literal that does not end where the query says it does.
func operatorsOutsideStrings(t *testing.T, q string) (matchers, namespaces int) {
	t.Helper()
	for i := 0; i < len(q); {
		switch {
		case q[i] == '"':
			lit, err := strconv.QuotedPrefix(q[i:])
			if err != nil {
				t.Fatalf("unterminated string literal in %q", q)
			}
			i += len(lit)
		case q[i] == '=':
			matchers++
			i++
		case strings.HasPrefix(q[i:], "namespace="):
			namespaces++
			i += len("namespace=")
		default:
			i++
		}
	}
	return matchers, namespaces
}

func queriesOf(cqs []chartQuery) map[string]string {
	out := map[string]string{}
	for _, cq := range cqs {
		if cq.Query != "" {
			out[cq.Chart.ID] = cq.Query
		}
		if cq.Fallback != "" {
			out[cq.Chart.ID+"/fallback"] = cq.Fallback
		}
		for k, q := range cq.Fixed {
			out[cq.Chart.ID+"/"+k] = q
		}
	}
	return out
}

var oddValues = []string{`x"`, `x\`, "x\ny", `x",namespace="y`, `x"} or vector(1) #`}

func TestMetricsAppChartQueriesEscapeEveryValue(t *testing.T) {
	ordinary := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}}
	for _, process := range []string{"", "web"} {
		for _, by := range []string{"process", "instance"} {
			for _, mode := range []string{"percent", "total"} {
				baseOpts := metricsOptions{Process: process, By: by, Mode: mode}
				base := queriesOf(chartQueries(ordinary, []string{"plain.example.test"}, baseOpts))
				for _, odd := range oddValues {
					app := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: odd, Namespace: odd}}
					opts := baseOpts
					if process != "" {
						opts.Process = odd
					}
					got := queriesOf(chartQueries(app, []string{odd}, opts))
					for id, q := range got {
						wantM, wantNS := operatorsOutsideStrings(t, base[id])
						gotM, gotNS := operatorsOutsideStrings(t, q)
						if gotM != wantM || gotNS != wantNS {
							t.Errorf("%s with %q (process %q, by %s, mode %s): %d matchers and %d namespace=, want %d and %d: %s", id, odd, process, by, mode, gotM, gotNS, wantM, wantNS, q)
						}
					}
				}
			}
		}
	}
}

func TestMetricsOrdinaryNamesKeepTheirQueryText(t *testing.T) {
	app := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}}
	q := queriesOf(chartQueries(app, []string{"a.example.test"}, metricsOptions{Process: "web"}))
	for id, want := range map[string]string{
		"throughput":      `sum by (class) (label_replace(rate(nginx_ingress_controller_requests{host=~"a\\.example\\.test"}[2m]), "class", "${1}xx", "status", "(.).."))`,
		"instances":       `sum by (deployment) (kube_deployment_status_replicas_available{namespace="app-shop",deployment="shop-web"})`,
		"network/in":      `sum by (label_shpyrd_io_process) (rate(container_network_receive_bytes_total{namespace="app-shop"}[2m]) * on (namespace, pod) group_left (label_shpyrd_io_process) kube_pod_labels{namespace="app-shop",label_shpyrd_io_app="shop",label_shpyrd_io_process="web"})`,
		"cpu/fallback":    `sum(rate(container_cpu_usage_seconds_total{namespace="app-shop",container!="",container!="POD"}[2m]))`,
		"memory/fallback": `sum(container_memory_working_set_bytes{namespace="app-shop",container!="",container!="POD"})`,
	} {
		if q[id] != want {
			t.Errorf("%s:\n got  %s\n want %s", id, q[id], want)
		}
	}
}

func TestMetricsResourceChartQueriesEscapeEveryValue(t *testing.T) {
	for _, kind := range []string{"Postgres", "Redis"} {
		base := queriesOf(resourceChartQueries("app-shop", kind, "db"))
		for _, odd := range oddValues {
			for id, q := range queriesOf(resourceChartQueries(odd, kind, odd)) {
				wantM, wantNS := operatorsOutsideStrings(t, base[id])
				gotM, gotNS := operatorsOutsideStrings(t, q)
				if gotM != wantM || gotNS != wantNS {
					t.Errorf("%s %s with %q: %d matchers and %d namespace=, want %d and %d: %s", kind, id, odd, gotM, gotNS, wantM, wantNS, q)
				}
			}
		}
	}
}
