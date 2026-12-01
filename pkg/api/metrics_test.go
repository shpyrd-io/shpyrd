package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// fakeSeries is one Prometheus result series.
type fakeSeries struct {
	Labels map[string]string
	Values []Point
}

// fakeAnswer replies to any query containing Match. Tests name a fragment of
// the PromQL rather than reproducing it, so a query can be reworded without
// rewriting every expectation.
type fakeAnswer struct {
	Match  string
	Series []fakeSeries
}

// fakeRecorder keeps the queries the server actually sent, which is the real
// subject of most of these tests.
type fakeRecorder struct {
	mu      sync.Mutex
	queries []string
}

func (r *fakeRecorder) add(q string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, q)
}

func (r *fakeRecorder) Queries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.queries...)
}

// Queried reports whether any query contained sub.
func (r *fakeRecorder) Queried(sub string) bool {
	for _, q := range r.Queries() {
		if strings.Contains(q, sub) {
			return true
		}
	}
	return false
}

func newFakeProm(t *testing.T, answers ...fakeAnswer) (*PromClient, *fakeRecorder) {
	t.Helper()
	rec := &fakeRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		rec.add(q)
		var result []map[string]any
		for _, a := range answers {
			if a.Match == "" || !strings.Contains(q, a.Match) {
				continue
			}
			for _, s := range a.Series {
				vals := make([][2]any, 0, len(s.Values))
				for _, p := range s.Values {
					// Prometheus sends the value as a string.
					vals = append(vals, [2]any{p[0], formatFloat(p[1])})
				}
				result = append(result, map[string]any{"metric": s.Labels, "values": vals})
			}
			break
		}
		if result == nil {
			result = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(srv.Close)
	return &PromClient{BaseURL: srv.URL, HTTP: srv.Client()}, rec
}

func formatFloat(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

// metricsApp is a project with two process types, which is what makes the
// process filter and per-instance grouping meaningful.
func metricsApp() *shpyrdv1.App {
	app := sampleApp("shop", "Running")
	app.Spec.Processes = map[string]shpyrdv1.Process{
		"web":    {Size: "shared-s"},
		"worker": {Size: "shared-s"},
	}
	app.Annotations = map[string]string{}
	return app
}

func getMetrics(t *testing.T, s *Server, query string) MetricsResponse {
	t.Helper()
	rec := do(t, s, "GET", "/api/projects/shop/metrics"+query, "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics%s: %d %s", query, rec.Code, rec.Body.String())
	}
	var out MetricsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Review Focus 1: a project Prometheus knows nothing about must render as
// empty charts, not as an error and not as a missing chart.
func TestMetricsWithNoDataReturnsEmptyCharts(t *testing.T) {
	prom, _ := newFakeProm(t) // every query answers with no series
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h")
	if len(out.Charts) == 0 {
		t.Fatal("no charts returned")
	}
	for _, ch := range out.Charts {
		if ch.Error != "" {
			t.Errorf("chart %q reported an error with no data: %s", ch.ID, ch.Error)
		}
		if ch.Series == nil {
			t.Errorf("chart %q has nil series; it must marshal as [] not null", ch.ID)
		}
	}
	want := []string{"throughput", "latency", "instances", "cpu", "memory", "network"}
	got := make([]string, 0, len(out.Charts))
	for _, ch := range out.Charts {
		got = append(got, ch.ID)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("chart set = %v, want %v", got, want)
	}
}

// The default request must keep behaving exactly as it does today: series
// named after the process, not the pod.
func TestMetricsByProcessIsTheDefault(t *testing.T) {
	prom, rec := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"label_shpyrd_io_process": "web"}, Values: []Point{{1000, 40}}},
			{Labels: map[string]string{"label_shpyrd_io_process": "worker"}, Values: []Point{{1000, 10}}},
		},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h")
	mem := chartByID(t, out, "memory")
	if len(mem.Series) != 2 || mem.Series[0].Name != "web" || mem.Series[1].Name != "worker" {
		t.Fatalf("memory series = %+v, want web and worker", mem.Series)
	}
	// Grouping by pod is what the instance mode adds; the default must not do it.
	if rec.Queried("by (pod") {
		t.Error("the default request grouped by pod")
	}
	// Task 9 touched the instances query and the network series names with no
	// process selected; a regression in either would have slipped past this
	// test if it only ever looked at memory.
	if rec.Queried(`deployment="`) {
		t.Error("the default instances query must not filter by deployment")
	}
	if net := chartByID(t, out, "network"); strings.Join(seriesNames(net), ",") != "in,out" {
		t.Errorf("default network series = %v, want in,out unchanged", seriesNames(net))
	}
}

func chartByID(t *testing.T, out MetricsResponse, id string) Chart {
	t.Helper()
	for _, ch := range out.Charts {
		if ch.ID == id {
			return ch
		}
	}
	t.Fatalf("no chart %q in %+v", id, out.Charts)
	return Chart{}
}

func TestMetricsRanges(t *testing.T) {
	prom, _ := newFakeProm(t)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	// Every documented range is accepted, and the step keeps the number of
	// points per series in a range a chart can actually draw.
	for _, tc := range []struct {
		rng      string
		wantStep int
	}{
		{"15m", 60},
		{"1h", 60},
		{"6h", 360},
		{"24h", 1440},
		{"7d", 10080},
	} {
		out := getMetrics(t, s, "?range="+tc.rng)
		if out.Range != tc.rng {
			t.Errorf("range echoed as %q, want %q", out.Range, tc.rng)
		}
		if out.Step != tc.wantStep {
			t.Errorf("range %s step = %d, want %d", tc.rng, out.Step, tc.wantStep)
		}
	}
	rec := do(t, s, "GET", "/api/projects/shop/metrics?range=30s", "", true)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("range=30s: %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "15m") {
		t.Error("the 400 should name the ranges that are allowed, including 15m")
	}
}

func TestMetricsTotalModeCarriesTheAllocation(t *testing.T) {
	prom, rec := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"label_shpyrd_io_process": "web"}, Values: []Point{{1000, 33554432}}},
		},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&mode=total")
	mem := chartByID(t, out, "memory")
	if mem.Unit != "bytes" {
		t.Errorf("memory unit in total mode = %q, want bytes", mem.Unit)
	}
	if len(mem.Series) != 1 {
		t.Fatalf("series = %+v", mem.Series)
	}
	// shared-s is 64Mi, so the line the UI draws is 67108864 bytes.
	if mem.Series[0].Reference != 67108864 {
		t.Errorf("reference = %v, want 67108864 (64Mi for shared-s)", mem.Series[0].Reference)
	}
	// Absolute mode must not divide by the request.
	if rec.Queried("kube_pod_container_resource_requests") {
		t.Error("total mode divided by the request")
	}

	// Percentage stays the default and keeps dividing by the request.
	out = getMetrics(t, s, "?range=1h")
	mem = chartByID(t, out, "memory")
	if mem.Unit != "%" {
		t.Errorf("default memory unit = %q, want %%", mem.Unit)
	}
	if mem.Series[0].Reference != 0 {
		t.Error("percentage mode needs no reference; 100% is the line")
	}
}

func TestMetricsTotalModeIgnoredOnAbsoluteCharts(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match:  "nginx_ingress_controller_requests",
		Series: []fakeSeries{{Labels: map[string]string{"class": "2xx"}, Values: []Point{{1000, 5}}}},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&mode=total")
	tp := chartByID(t, out, "throughput")
	if tp.Unit != "rps" {
		t.Errorf("throughput unit = %q; mode must not touch charts that are always absolute", tp.Unit)
	}
	for _, sr := range tp.Series {
		if sr.Reference != 0 {
			t.Errorf("throughput series %q got a reference; it has no allocation", sr.Name)
		}
	}
}

// Review Focus 2: the size was renamed or removed from the catalog after the
// project was deployed. The series must still render; only the line is lost.
func TestMetricsUnknownSizeDropsOnlyTheReference(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"label_shpyrd_io_process": "web"}, Values: []Point{{1000, 1024}}},
		},
	})
	app := metricsApp()
	app.Spec.Processes["web"] = shpyrdv1.Process{Size: "size-that-was-deleted"}
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&mode=total")
	mem := chartByID(t, out, "memory")
	if mem.Error != "" {
		t.Errorf("an unknown size must not fail the chart: %s", mem.Error)
	}
	if len(mem.Series) != 1 || len(mem.Series[0].Points) != 1 {
		t.Fatalf("series lost with an unknown size: %+v", mem.Series)
	}
	if mem.Series[0].Reference != 0 {
		t.Errorf("reference = %v, want 0 when the size is unknown", mem.Series[0].Reference)
	}
}

// podFor builds a live pod of a process, which is what gives an instance its
// name. Creation order decides the ordinal.
func podFor(app, process, name string, ageMinutes int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "app-" + app,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Duration(ageMinutes) * time.Minute)),
			Labels:            map[string]string{shpyrdv1.LabelApp: app, shpyrdv1.LabelProcess: process},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func TestMetricsByInstanceNamesSeriesNotPods(t *testing.T) {
	prom, rec := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-old", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-new", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
		},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app},
		podFor("shop", "web", "shop-web-old", 30),
		podFor("shop", "web", "shop-web-new", 10),
	)

	out := getMetrics(t, s, "?range=1h&by=instance")
	mem := chartByID(t, out, "memory")
	names := seriesNames(mem)
	if strings.Join(names, ",") != "web.1,web.2" {
		t.Fatalf("series = %v, want web.1,web.2", names)
	}
	for _, n := range names {
		if strings.Contains(n, "shop-web") {
			t.Errorf("series %q leaks a pod name", n)
		}
	}
	if !rec.Queried("by (pod") {
		t.Error("by=instance must group the query by pod")
	}
	if !mem.InstanceCapable {
		t.Error("memory must report itself instance capable")
	}
}

// Review Focus 5 and the replaced-instance rule: a pod in the data that is no
// longer live is its own series, hidden unless asked for, and the chart says so.
func TestMetricsReplacedInstances(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-gone", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{2000, 20}}},
		},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))

	out := getMetrics(t, s, "?range=1h&by=instance")
	mem := chartByID(t, out, "memory")
	if strings.Join(seriesNames(mem), ",") != "web.1" {
		t.Errorf("replaced instances must be hidden by default, got %v", seriesNames(mem))
	}
	if mem.Note != "1 replaced instance hidden" {
		t.Errorf("note = %q, want the singular \"1 replaced instance hidden\"", mem.Note)
	}

	out = getMetrics(t, s, "?range=1h&by=instance&replaced=true")
	mem = chartByID(t, out, "memory")
	names := seriesNames(mem)
	if strings.Join(names, ",") != "web.1,replaced 1" {
		t.Fatalf("series = %v, want web.1 ahead of replaced 1", names)
	}
	for _, n := range names {
		if strings.Contains(n, "shop-web-gone") {
			t.Errorf("series %q leaks a pod name", n)
		}
	}
}

// A replaced instance is still an instance of a process, and the allocation it
// was measured against is the one that process has. Its display name ("replaced
// 1") no longer says which process that was, so reading the process back out of
// the name lost the reference — and once one series in a chart had none, the
// agreement rule in aggregateGroup dropped the line for the whole chart.
// Showing the replaced instances must not erase the allocation line.
func TestMetricsReplacedInstanceKeepsItsAllocation(t *testing.T) {
	answer := fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-gone", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
		},
	}
	// shared-s is 64Mi; both pods are web, so both are measured against it.
	const shareds = 67108864.0

	prom, _ := newFakeProm(t, answer)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))

	mem := chartByID(t, getMetrics(t, s, "?range=1h&mode=total&by=instance&replaced=true"), "memory")
	if names := seriesNames(mem); strings.Join(names, ",") != "web.1,replaced 1" {
		t.Fatalf("series = %v, want web.1 and replaced 1", names)
	}
	for _, sr := range mem.Series {
		if sr.Reference != shareds {
			t.Errorf("series %q reference = %v, want %v: it is a web instance whatever its name says",
				sr.Name, sr.Reference, shareds)
		}
	}

	// And the aggregate over them keeps the line, because the group agrees: two
	// instances of one process, so twice one allocation.
	prom, _ = newFakeProm(t, answer)
	s, _ = newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))
	mem = chartByID(t, getMetrics(t, s, "?range=1h&mode=total&by=instance&replaced=true&agg=sum"), "memory")
	if len(mem.Series) != 1 || mem.Series[0].Name != "sum web" {
		t.Fatalf("series = %v, want one sum web", seriesNames(mem))
	}
	if mem.Series[0].Reference != 2*shareds {
		t.Errorf("reference = %v, want %v (64Mi x 2 instances), not 0",
			mem.Series[0].Reference, 2*shareds)
	}
}

// "replaced 2" has to mean one pod for the whole response, and mean the same
// pod again on the next poll. The charts are the hard part: cpu and memory
// filter on container!="" while the network query does not, so they see
// different pods, and numbering them as each chart's answer arrived made the
// number depend on which goroutine got there first — the same pod was
// "replaced 1" on one 30-second poll and "replaced 2" on the next, shuffling
// the legend and the colours under whoever was watching.
func TestMetricsReplacedNumberingIsOneNumberingForTheResponse(t *testing.T) {
	// The dead pod memory knows about is not the one network knows about, which
	// is what no single chart can number consistently on its own.
	memSeries := []fakeSeries{
		{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
		{Labels: map[string]string{"pod": "shop-web-dead-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
	}
	netSeries := []fakeSeries{
		{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 5}}},
		{Labels: map[string]string{"pod": "shop-web-dead-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 6}}},
	}
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_memory_working_set_bytes", Series: memSeries},
		fakeAnswer{Match: "container_network_receive_bytes_total", Series: netSeries},
		fakeAnswer{Match: "container_network_transmit_bytes_total", Series: netSeries},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))

	// dead-a sorts before dead-b, so dead-a is 1 on every chart of every
	// response — including the charts that never saw it.
	const wantMem = "web.1,replaced 2"
	const wantNet = "web.1 in,web.1 out,replaced 1 in,replaced 1 out"
	for i := 0; i < 20; i++ {
		rec := do(t, s, "GET", "/api/projects/shop/metrics?range=1h&by=instance&replaced=true", "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		// The pods now travel with the series all the way to this pass, across
		// every chart of the response, so check the whole body rather than the
		// names alone (RFC-0011).
		if strings.Contains(rec.Body.String(), "shop-web-") {
			t.Fatalf("a pod name reached the response: %s", rec.Body.String())
		}
		var out MetricsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		gotMem := strings.Join(seriesNames(chartByID(t, out, "memory")), ",")
		gotNet := strings.Join(seriesNames(chartByID(t, out, "network")), ",")
		if gotMem != wantMem || gotNet != wantNet {
			t.Fatalf("request %d: memory = %q, network = %q; want %q and %q on every request",
				i, gotMem, gotNet, wantMem, wantNet)
		}
	}
}

// Review Focus 3: the data carries a process the App no longer declares.
func TestMetricsUnknownProcessStillAppears(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-frontend-1", "label_shpyrd_io_process": "frontend"}, Values: []Point{{1000, 10}}},
		},
	})
	app := metricsApp() // declares web and worker, not frontend
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&by=instance&replaced=true")
	mem := chartByID(t, out, "memory")
	if len(mem.Series) != 1 {
		t.Fatalf("a process the App no longer declares was dropped: %+v", mem.Series)
	}
	if mem.Error != "" {
		t.Errorf("unexpected chart error: %s", mem.Error)
	}
}

// Review Focus 4: a big project must not swamp the response.
func TestMetricsInstanceSeriesAreCapped(t *testing.T) {
	var series []fakeSeries
	var objs []interface{}
	for i := 0; i < maxInstances+10; i++ {
		pod := fmt.Sprintf("shop-web-%03d", i)
		series = append(series, fakeSeries{
			Labels: map[string]string{"pod": pod, "label_shpyrd_io_process": "web"},
			Values: []Point{{1000, float64(i)}},
		})
		objs = append(objs, podFor("shop", "web", pod, maxInstances+10-i))
	}
	prom, _ := newFakeProm(t, fakeAnswer{Match: "container_memory_working_set_bytes", Series: series})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, objs...)

	out := getMetrics(t, s, "?range=1h&by=instance")
	mem := chartByID(t, out, "memory")
	if len(mem.Series) != maxInstances {
		t.Fatalf("series = %d, want the cap of %d", len(mem.Series), maxInstances)
	}
	if !strings.Contains(mem.Note, "more") {
		t.Errorf("the chart must report what it left out, note = %q", mem.Note)
	}
	// The ordinal is a number, not text: the cap keeps web.1 to web.40 rather
	// than the lexicographic slice that would stop at web.19 and web.2.
	names := seriesNames(mem)
	if names[0] != "web.1" || names[1] != "web.2" || names[maxInstances-1] != fmt.Sprintf("web.%d", maxInstances) {
		t.Errorf("series = %v, want web.1, web.2 ... web.%d in numeric order", names, maxInstances)
	}
}

func TestMetricsProcessFilterAndIgnoringCharts(t *testing.T) {
	prom, rec := newFakeProm(t, fakeAnswer{
		Match:  "nginx_ingress_controller_requests",
		Series: []fakeSeries{{Labels: map[string]string{"class": "2xx"}, Values: []Point{{1000, 5}}}},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&by=instance&process=web")
	// The process reaches the queries that have a process...
	if !rec.Queried(`label_shpyrd_io_process="web"`) {
		t.Error("the process filter never reached a query")
	}
	// ...and the edge charts say plainly that they cannot honour it.
	tp := chartByID(t, out, "throughput")
	if tp.InstanceCapable {
		t.Error("throughput is measured at the edge and cannot be per instance")
	}
	for _, q := range rec.Queries() {
		if strings.Contains(q, "nginx_ingress_controller_requests") && strings.Contains(q, "by (pod") {
			t.Error("an edge query was grouped by pod")
		}
	}
}

// The owner's manual test found this: with a process selected, cpu, memory
// and network series narrowed down but instances kept showing every process
// type. Deployments are named "<app>-<process>", so the fix is a query
// filter, not a client-side one — proven here by two answers that only the
// filtered query text can tell apart.
func TestMetricsInstancesChartHonoursProcess(t *testing.T) {
	prom, rec := newFakeProm(t,
		fakeAnswer{
			Match: `deployment="shop-worker"`,
			Series: []fakeSeries{
				{Labels: map[string]string{"deployment": "shop-worker"}, Values: []Point{{1000, 3}}},
			},
		},
		fakeAnswer{
			Match: "kube_deployment_status_replicas_available",
			Series: []fakeSeries{
				{Labels: map[string]string{"deployment": "shop-web"}, Values: []Point{{1000, 2}}},
				{Labels: map[string]string{"deployment": "shop-worker"}, Values: []Point{{1000, 3}}},
			},
		},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	// No process selected: every deployment still shows, query unfiltered.
	out := getMetrics(t, s, "?range=1h")
	inst := chartByID(t, out, "instances")
	if strings.Join(seriesNames(inst), ",") != "web,worker" {
		t.Fatalf("instances series = %v, want web,worker with no process filter", seriesNames(inst))
	}
	if inst.InstanceCapable {
		t.Error("instances has no per-instance breakdown; instanceCapable must stay false")
	}
	if rec.Queried(`deployment="shop-`) {
		t.Error("the default instances query must not filter by deployment")
	}

	// process=worker: the query itself is constrained to that one deployment,
	// so only the worker series comes back.
	out = getMetrics(t, s, "?range=1h&process=worker")
	inst = chartByID(t, out, "instances")
	if strings.Join(seriesNames(inst), ",") != "worker" {
		t.Fatalf("instances series = %v, want only worker when process=worker", seriesNames(inst))
	}
}

// The network chart already filters correctly when a process is selected —
// its query joins the process label in — but both series were named "in" and
// "out" regardless, so the chart looked unfiltered on screen. Selecting one
// process, with the default by=process grouping, must rename the series.
func TestMetricsNetworkNamesSeriesByProcess(t *testing.T) {
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_network_receive_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{}, Values: []Point{{1000, 10}}},
		}},
		fakeAnswer{Match: "container_network_transmit_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{}, Values: []Point{{1000, 20}}},
		}},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&process=worker")
	net := chartByID(t, out, "network")
	if strings.Join(seriesNames(net), ",") != "worker in,worker out" {
		t.Fatalf("network series = %v, want worker in and worker out with process=worker", seriesNames(net))
	}

	// With no process the query genuinely sums across every process, so
	// naming it after one would be wrong; the series stay in/out.
	out = getMetrics(t, s, "?range=1h")
	net = chartByID(t, out, "network")
	if strings.Join(seriesNames(net), ",") != "in,out" {
		t.Fatalf("default network series = %v, want in,out", seriesNames(net))
	}
}

// by=instance already names network series "<instance> in"/"<instance> out"
// off the pod, a code path entirely separate from the by=process rename
// above; selecting a process too must not double up the naming.
func TestMetricsNetworkByInstanceIgnoresProcessNaming(t *testing.T) {
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_network_receive_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-worker-live", "label_shpyrd_io_process": "worker"}, Values: []Point{{1000, 10}}},
		}},
		fakeAnswer{Match: "container_network_transmit_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-worker-live", "label_shpyrd_io_process": "worker"}, Values: []Point{{1000, 20}}},
		}},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "worker", "shop-worker-live", 5))

	out := getMetrics(t, s, "?range=1h&by=instance&process=worker")
	net := chartByID(t, out, "network")
	if strings.Join(seriesNames(net), ",") != "worker.1 in,worker.1 out" {
		t.Fatalf("network series = %v, want worker.1 in and worker.1 out, unchanged by the process-naming fix", seriesNames(net))
	}
}

// directionOf is what aggregate leans on to read a direction back off a series
// name, and the only thing still read back off a name at all — the process now
// travels with the series instead. Every name shape the handler produces has to
// parse through it, including a replaced instance's, whose own name contains a
// space and would otherwise be cut in the wrong place.
func TestMetricsDirectionParsesOutOfEveryNameShape(t *testing.T) {
	for name, want := range map[string]string{
		"worker in":      "in",
		"worker out":     "out",
		"web.2 in":       "in",
		"replaced 3 in":  "in",
		"replaced 3 out": "out",
		"replaced 3":     "",
		"web.2":          "",
		"worker":         "",
	} {
		if got := directionOf(name); got != want {
			t.Errorf("directionOf(%q) = %q, want %q", name, got, want)
		}
	}
}

// process is an unvalidated query parameter (Review Focus 3 rules out
// validating it, since a process still present in the metric data but no
// longer declared by the App must keep appearing). A raw %s here would let a
// crafted value close the deployment matcher's string literal and open a
// second, unrelated series selector with its own namespace filter — reading
// another project's metrics through a filter meant to scope to one process.
func TestMetricsInstancesQueryEscapesProcess(t *testing.T) {
	const inj = `x"} or kube_deployment_status_replicas_available{namespace="other`
	want := `sum by (deployment) (kube_deployment_status_replicas_available{namespace="app-shop",deployment="shop-x\"} or kube_deployment_status_replicas_available{namespace=\"other"})`
	if got := instancesQuery("app-shop", "shop-"+inj, inj); got != want {
		t.Fatalf("instancesQuery with a crafted process = %q, want %q", got, want)
	}

	// End to end: the handler must still send exactly one namespace matcher
	// for the instances chart's query, never a second one smuggled in through
	// an unescaped process value.
	prom, rec := newFakeProm(t)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})
	getMetrics(t, s, "?range=1h&process="+url.QueryEscape(inj))
	for _, q := range rec.Queries() {
		// "by (deployment)" is unique to the instances query; the injected
		// process value itself contains the metric name, so matching on that
		// alone would also catch cpu/memory/network's own (correctly
		// escaped) process filter and report a false positive.
		if !strings.Contains(q, "by (deployment)") {
			continue
		}
		if n := strings.Count(q, `namespace="`); n != 1 {
			t.Errorf("instances query has %d namespace matchers, want 1: %s", n, q)
		}
	}
}

// aggregate is an instance-breakdown control: a chart that never breaks down
// by instance (latency, measured at the edge) has nothing for it to
// collapse. Before this fix, by=instance&agg=sum folded latency's p50, p95
// and p99 into one series named "sum" — blending percentiles together,
// meaningless on its own terms and exactly the class of bug the owner
// reported: a control acting on a chart it does not apply to.
func TestMetricsAggregationIgnoredOnInstanceIncapableCharts(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match:  "nginx_ingress_controller_request_duration_seconds_bucket",
		Series: []fakeSeries{{Labels: map[string]string{"le": "0.5"}, Values: []Point{{1000, 5}}}},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&by=instance&agg=sum")
	lat := chartByID(t, out, "latency")
	if names := seriesNames(lat); strings.Join(names, ",") != "p50,p95,p99" {
		t.Fatalf("latency series = %v, want p50,p95,p99 unaggregated", names)
	}
	if lat.InstanceCapable {
		t.Error("latency is measured at the edge and cannot be per instance")
	}
}

func seriesNames(ch Chart) []string {
	out := make([]string, 0, len(ch.Series))
	for _, s := range ch.Series {
		out = append(out, s.Name)
	}
	return out
}

// Network is built from two sub-queries keyed by direction rather than by pod,
// so its per-instance names are the one set this handler composes itself: one
// series per instance per direction. Latency has the same shape and must stay
// untouched, since it is measured at the edge.
func TestMetricsNetworkByInstanceKeepsTheDirection(t *testing.T) {
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_network_receive_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-gone", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 30}}},
		}},
		fakeAnswer{Match: "container_network_transmit_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
			{Labels: map[string]string{"pod": "shop-web-gone", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 40}}},
		}},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))

	out := getMetrics(t, s, "?range=1h&by=instance")
	net := chartByID(t, out, "network")
	if strings.Join(seriesNames(net), ",") != "web.1 in,web.1 out" {
		t.Fatalf("network series = %v, want web.1 in and web.1 out", seriesNames(net))
	}
	// Both directions of one replaced pod are one hidden instance, not two.
	if !strings.HasPrefix(net.Note, "1 replaced") {
		t.Errorf("note = %q, want one hidden instance, not one per direction", net.Note)
	}
	if lat := chartByID(t, out, "latency"); lat.InstanceCapable ||
		strings.Join(seriesNames(lat), ",") != "p50,p95,p99" {
		t.Errorf("latency is measured at the edge and must keep its percentiles, got %v", seriesNames(lat))
	}

	// The default keeps the two whole-project series it draws today.
	out = getMetrics(t, s, "?range=1h")
	if net = chartByID(t, out, "network"); strings.Join(seriesNames(net), ",") != "in,out" {
		t.Errorf("default network series = %v, want in,out", seriesNames(net))
	}
}

// Asking for the replaced instances must never cost the live ones: the cap is
// applied after an ordering that puts every live instance first. Without that,
// a project with a cap's worth of churn would chart nothing but dead pods.
func TestMetricsReplacedInstancesNeverDisplaceLiveOnes(t *testing.T) {
	var series []fakeSeries
	for i := 0; i < maxInstances; i++ {
		series = append(series, fakeSeries{
			Labels: map[string]string{"pod": fmt.Sprintf("shop-web-gone-%03d", i), "label_shpyrd_io_process": "web"},
			Values: []Point{{1000, float64(i)}},
		})
	}
	// Last in the data, so only the ordering can bring it to the front.
	series = append(series, fakeSeries{
		Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"},
		Values: []Point{{1000, 99}},
	})
	prom, _ := newFakeProm(t, fakeAnswer{Match: "container_memory_working_set_bytes", Series: series})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))

	out := getMetrics(t, s, "?range=1h&by=instance&replaced=true")
	mem := chartByID(t, out, "memory")
	names := seriesNames(mem)
	if len(names) != maxInstances {
		t.Fatalf("series = %d, want the cap of %d", len(names), maxInstances)
	}
	if names[0] != "web.1" {
		t.Errorf("series[0] = %q, want the live instance ahead of every replaced one", names[0])
	}
	for _, n := range names[1:] {
		if !strings.HasPrefix(n, "replaced ") {
			t.Errorf("series %q is live but sorted after a replaced one", n)
		}
	}
	// Replaced instances are ordered by their own number too, so the one the cap
	// drops is the last of them.
	if names[1] != "replaced 1" || names[maxInstances-1] != fmt.Sprintf("replaced %d", maxInstances-1) {
		t.Errorf("series = %v, want replaced 1 ... replaced %d", names, maxInstances-1)
	}
	if mem.Note != "1 more instance not shown" {
		t.Errorf("note = %q, want the singular \"1 more instance not shown\"", mem.Note)
	}
}

// The two network sub-queries are two Prometheus calls, so one can fail after
// the other has already produced pod-keyed series. Nothing the handler returns
// on that path may carry a pod name.
func TestMetricsNetworkPartialFailureLeaksNoPodName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/json")
		// "in" is queried first and succeeds; "out" times out.
		if strings.Contains(q, "container_network_transmit_bytes_total") {
			w.WriteHeader(http.StatusGatewayTimeout)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "error", "errorType": "timeout", "error": "query timed out",
			})
			return
		}
		result := []map[string]any{}
		if strings.Contains(q, "container_network_receive_bytes_total") {
			result = append(result, map[string]any{
				"metric": map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"},
				"values": [][2]any{{1000, "10"}},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(srv.Close)
	app := metricsApp()
	s, _ := newTestServer(t, &PromClient{BaseURL: srv.URL, HTTP: srv.Client()},
		[]client.Object{app}, podFor("shop", "web", "shop-web-live", 5))

	rec := do(t, s, "GET", "/api/projects/shop/metrics?range=1h&by=instance", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// The whole response, not just the one chart: a pod name anywhere is a leak.
	if strings.Contains(rec.Body.String(), "shop-web-live") {
		t.Errorf("a pod name reached the response: %s", rec.Body.String())
	}
	var out MetricsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	net := chartByID(t, out, "network")
	if net.Error == "" {
		t.Error("the failed direction must be reported, not swallowed")
	}
	if len(net.Series) != 0 {
		t.Errorf("a failed chart drew %d series: %+v", len(net.Series), net.Series)
	}
}

// A failed pod list must not read as a project whose every instance was
// replaced: hidden by default, that would return empty charts and no error.
func TestMetricsPodListFailureIsReportedNotMislabelled(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
		},
	})
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))
	s.kube.Kube.(*kubefake.Clientset).PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcdserver: request timed out")
	})

	out := getMetrics(t, s, "?range=1h&by=instance")
	mem := chartByID(t, out, "memory")
	if mem.Error == "" {
		t.Errorf("a failed pod list must reach the chart as an error, got note %q and series %+v", mem.Note, mem.Series)
	}
	if len(mem.Series) != 0 {
		t.Errorf("series drawn from names that could not be resolved: %+v", mem.Series)
	}
	if strings.Contains(mem.Note, "replaced") {
		t.Errorf("note = %q; a live instance was labelled replaced because the list failed", mem.Note)
	}
	// By process the charts need no pod names at all, so they still render.
	out = getMetrics(t, s, "?range=1h")
	if mem = chartByID(t, out, "memory"); mem.Error != "" || len(mem.Series) != 1 {
		t.Errorf("by process must not depend on the pod list: error %q, series %+v", mem.Error, mem.Series)
	}
}

// The cap counts instances, not series, so it admits the same number of
// instances on the chart that draws two series for each of them.
func TestMetricsNetworkCapCountsInstancesNotSeries(t *testing.T) {
	const over = 5
	var in, outbound []fakeSeries
	var objs []interface{}
	for i := 0; i < maxInstances+over; i++ {
		pod := fmt.Sprintf("shop-web-%03d", i)
		labels := map[string]string{"pod": pod, "label_shpyrd_io_process": "web"}
		in = append(in, fakeSeries{Labels: labels, Values: []Point{{1000, float64(i)}}})
		outbound = append(outbound, fakeSeries{Labels: labels, Values: []Point{{1000, float64(i) * 2}}})
		objs = append(objs, podFor("shop", "web", pod, maxInstances+over-i))
	}
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_network_receive_bytes_total", Series: in},
		fakeAnswer{Match: "container_network_transmit_bytes_total", Series: outbound},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, objs...)

	got := chartByID(t, getMetrics(t, s, "?range=1h&by=instance"), "network")
	if len(got.Series) != 2*maxInstances {
		t.Errorf("series = %d, want %d instances at two series each", len(got.Series), maxInstances)
	}
	// Both directions of a kept instance are kept, and the note counts the
	// instances that are missing rather than their series.
	names := seriesNames(got)
	if names[0] != "web.1 in" || names[1] != "web.1 out" {
		t.Errorf("series = %v, want both directions of web.1 first", names[:2])
	}
	if got.Note != fmt.Sprintf("%d more instances not shown", over) {
		t.Errorf("note = %q, want %d instances missing", got.Note, over)
	}
}

// The by-process default must not pay for the pod list, which is the only
// thing keeping a Kubernetes call off a request that repeats every 30 seconds.
func TestMetricsByProcessListsNoPods(t *testing.T) {
	prom, _ := newFakeProm(t)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-live", 5))
	cs := s.kube.Kube.(*kubefake.Clientset)

	getMetrics(t, s, "?range=1h")
	for _, a := range cs.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "pods" {
			t.Fatal("the by-process default listed the pods")
		}
	}
	// And the instance breakdown does, since that is what needs the names.
	cs.ClearActions()
	getMetrics(t, s, "?range=1h&by=instance")
	listed := false
	for _, a := range cs.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "pods" {
			listed = true
		}
	}
	if !listed {
		t.Error("by=instance must list the pods to name them")
	}
}

// The namer selects exactly what the Logs tab selects, so a pod with no process
// label — a build, a one-off — is an instance on neither tab. Named off the app
// label alone it would become "app.1", a name the Logs tab never shows.
func TestMetricsPodWithoutProcessIsNoInstance(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-build-abc"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-live", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
		},
	})
	build := podFor("shop", "web", "shop-build-abc", 20)
	delete(build.Labels, shpyrdv1.LabelProcess)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app}, build, podFor("shop", "web", "shop-web-live", 5))

	out := getMetrics(t, s, "?range=1h&by=instance&replaced=true")
	names := seriesNames(chartByID(t, out, "memory"))
	for _, n := range names {
		if strings.HasPrefix(n, "app.") {
			t.Errorf("series %q names a pod the Logs tab would not call an instance", n)
		}
	}
	if strings.Join(names, ",") != "web.1,replaced 1" {
		t.Fatalf("series = %v, want web.1 and the build pod as replaced 1", names)
	}
}

func TestMetricsAggregation(t *testing.T) {
	answer := fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}, {2000, 30}}},
			{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}, {2000, 50}}},
		},
	}
	// The name carries the process the instances belonged to: "sum" alone
	// would not say what was summed on a project with more than one.
	for _, tc := range []struct {
		agg  string
		name string
		at1  float64
		at2  float64
	}{
		{"sum", "sum web", 30, 80},
		{"avg", "avg web", 15, 40},
		{"max", "max web", 20, 50},
	} {
		prom, _ := newFakeProm(t, answer)
		app := metricsApp()
		s, _ := newTestServer(t, prom, []client.Object{app},
			podFor("shop", "web", "shop-web-a", 20), podFor("shop", "web", "shop-web-b", 10))

		out := getMetrics(t, s, "?range=1h&by=instance&agg="+tc.agg)
		mem := chartByID(t, out, "memory")
		if len(mem.Series) != 1 {
			t.Fatalf("agg=%s produced %d series, want 1: %v", tc.agg, len(mem.Series), seriesNames(mem))
		}
		if mem.Series[0].Name != tc.name {
			t.Errorf("agg=%s series name = %q, want %q", tc.agg, mem.Series[0].Name, tc.name)
		}
		pts := mem.Series[0].Points
		if len(pts) != 2 || pts[0][1] != tc.at1 || pts[1][1] != tc.at2 {
			t.Errorf("agg=%s points = %v, want %v then %v", tc.agg, pts, tc.at1, tc.at2)
		}
	}

	// agg with the default grouping is meaningless, and ignored rather than
	// refused: the aggregation is already implied.
	prom, _ := newFakeProm(t, answer)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app})
	if rec := do(t, s, "GET", "/api/projects/shop/metrics?range=1h&agg=sum", "", true); rec.Code != http.StatusOK {
		t.Errorf("agg with by=process: %d, want 200 (ignored)", rec.Code)
	}
	// An aggregation nobody defined is a client bug worth naming.
	if rec := do(t, s, "GET", "/api/projects/shop/metrics?range=1h&by=instance&agg=median", "", true); rec.Code != http.StatusBadRequest {
		t.Errorf("agg=median: %d, want 400", rec.Code)
	}
}

// Network's series carry a direction suffix ("web.1 in", "web.1 out"), so
// collapsing every instance into a single series would sum inbound and
// outbound traffic together and silently lose which was which. Aggregation
// must instead run once per direction.
func TestMetricsAggregationKeepsDirectionsSeparate(t *testing.T) {
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_network_receive_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
		}},
		fakeAnswer{Match: "container_network_transmit_bytes_total", Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 100}}},
			{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 200}}},
		}},
	)
	app := metricsApp()
	s, _ := newTestServer(t, prom, []client.Object{app},
		podFor("shop", "web", "shop-web-a", 20), podFor("shop", "web", "shop-web-b", 10))

	out := getMetrics(t, s, "?range=1h&by=instance&agg=sum")
	net := chartByID(t, out, "network")
	if len(net.Series) != 2 {
		t.Fatalf("agg=sum produced %d network series, want 2 (one per direction): %v", len(net.Series), seriesNames(net))
	}
	names := seriesNames(net)
	if names[0] != "sum web in" || names[1] != "sum web out" {
		t.Fatalf("network series = %v, want sum web in and sum web out, not merged across directions", names)
	}
	if v := net.Series[0].Points[0][1]; v != 30 {
		t.Errorf("sum in = %v, want 30 (10+20)", v)
	}
	if v := net.Series[1].Points[0][1]; v != 300 {
		t.Errorf("sum out = %v, want 300 (100+200)", v)
	}
}

// The reference line an aggregate is measured against only means something
// when every instance folded into it shares the same allocation: a sum is
// measured against the sum of those allocations, an average or a max against
// the single allocation they share, and a mix of allocations draws no line
// at all rather than one that is wrong for some of the instances.
func TestMetricsAggregationReference(t *testing.T) {
	// shared-s (both web and worker's default size): 0.5 cores, the size's
	// CPU and the container's limit; the request is a share of it and is
	// not what the chart measures against. Sizes set no burst ceiling
	// above their CPU, so Burst stays 0.
	t.Run("sum multiplies the reference", func(t *testing.T) {
		prom, _ := newFakeProm(t, fakeAnswer{
			Match: "container_cpu_usage_seconds_total",
			Series: []fakeSeries{
				{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.1}}},
				{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.2}}},
			},
		})
		app := metricsApp()
		s, _ := newTestServer(t, prom, []client.Object{app},
			podFor("shop", "web", "shop-web-a", 20), podFor("shop", "web", "shop-web-b", 10))

		out := getMetrics(t, s, "?range=1h&mode=total&by=instance&agg=sum")
		cpu := chartByID(t, out, "cpu")
		if len(cpu.Series) != 1 {
			t.Fatalf("series = %d, want 1: %v", len(cpu.Series), seriesNames(cpu))
		}
		if cpu.Series[0].Reference != 1.0 {
			t.Errorf("reference = %v, want 1.0 (0.5 x 2 instances)", cpu.Series[0].Reference)
		}
		if cpu.Series[0].Burst != 0 {
			t.Errorf("burst = %v, want none: the size's CPU is the ceiling", cpu.Series[0].Burst)
		}
	})

	t.Run("avg and max keep the single allocation", func(t *testing.T) {
		for _, agg := range []string{"avg", "max"} {
			prom, _ := newFakeProm(t, fakeAnswer{
				Match: "container_cpu_usage_seconds_total",
				Series: []fakeSeries{
					{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.1}}},
					{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.2}}},
				},
			})
			app := metricsApp()
			s, _ := newTestServer(t, prom, []client.Object{app},
				podFor("shop", "web", "shop-web-a", 20), podFor("shop", "web", "shop-web-b", 10))

			out := getMetrics(t, s, "?range=1h&mode=total&by=instance&agg="+agg)
			cpu := chartByID(t, out, "cpu")
			if len(cpu.Series) != 1 {
				t.Fatalf("agg=%s series = %d, want 1: %v", agg, len(cpu.Series), seriesNames(cpu))
			}
			if cpu.Series[0].Reference != 0.5 {
				t.Errorf("agg=%s reference = %v, want 0.5, unmultiplied", agg, cpu.Series[0].Reference)
			}
			if cpu.Series[0].Burst != 0 {
				t.Errorf("agg=%s burst = %v, want none", agg, cpu.Series[0].Burst)
			}
		}
	})

	// Two process types at different sizes used to be the case that dropped the
	// reference: they collapsed into one series whose allocations disagreed.
	// They are now two series, each measured against its own allocation, which
	// is the only reading of a sum across sizes that means anything.
	t.Run("different process types aggregate apart and each keeps its reference", func(t *testing.T) {
		prom, _ := newFakeProm(t, fakeAnswer{
			Match: "container_cpu_usage_seconds_total",
			Series: []fakeSeries{
				{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.1}}},
				{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.2}}},
				{Labels: map[string]string{"pod": "shop-worker-a", "label_shpyrd_io_process": "worker"}, Values: []Point{{1000, 0.5}}},
			},
		})
		app := metricsApp()
		// dedicated-s is a whole core, genuinely different from web's
		// shared-s 0.5.
		app.Spec.Processes["worker"] = shpyrdv1.Process{Size: "dedicated-s"}
		s, _ := newTestServer(t, prom, []client.Object{app},
			podFor("shop", "web", "shop-web-a", 20), podFor("shop", "web", "shop-web-b", 15),
			podFor("shop", "worker", "shop-worker-a", 20))

		out := getMetrics(t, s, "?range=1h&mode=total&by=instance&agg=sum")
		cpu := chartByID(t, out, "cpu")
		if names := seriesNames(cpu); strings.Join(names, ",") != "sum web,sum worker" {
			t.Fatalf("series = %v, want sum web and sum worker kept apart", names)
		}
		// web: two shared-s instances, so 2 x 0.5 cores.
		if cpu.Series[0].Reference != 1.0 || cpu.Series[0].Burst != 0 {
			t.Errorf("sum web reference = %v, burst = %v, want 1.0 and none",
				cpu.Series[0].Reference, cpu.Series[0].Burst)
		}
		if v := cpu.Series[0].Points[0][1]; v != 0.30000000000000004 && v != 0.3 {
			t.Errorf("sum web = %v, want 0.3 (0.1+0.2) and nothing from worker", v)
		}
		// worker: one dedicated-s instance, a whole core.
		if cpu.Series[1].Reference != 1.0 || cpu.Series[1].Burst != 0 {
			t.Errorf("sum worker reference = %v, burst = %v, want 1.0 and no burst",
				cpu.Series[1].Reference, cpu.Series[1].Burst)
		}
		if v := cpu.Series[1].Points[0][1]; v != 0.5 {
			t.Errorf("sum worker = %v, want 0.5, not blended with web", v)
		}
	})
}

// A percentage is where blending process types is most obviously wrong: 90% of
// one allocation plus 80% of another is not 170% of anything, and the legend
// that said "sum" no longer said whose. This is the default mode, which is what
// made it worth a test of its own.
func TestMetricsAggregationDoesNotBlendProcessTypesInPercentMode(t *testing.T) {
	prom, _ := newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 90}}},
			{Labels: map[string]string{"pod": "shop-worker-a", "label_shpyrd_io_process": "worker"}, Values: []Point{{1000, 80}}},
		},
	})
	app := metricsApp()
	app.Spec.Processes["worker"] = shpyrdv1.Process{Size: "dedicated-s"}
	s, _ := newTestServer(t, prom, []client.Object{app},
		podFor("shop", "web", "shop-web-a", 20), podFor("shop", "worker", "shop-worker-a", 20))

	mem := chartByID(t, getMetrics(t, s, "?range=1h&by=instance&agg=sum"), "memory")
	if mem.Unit != "%" {
		t.Fatalf("unit = %q, want %% (percent is the default mode)", mem.Unit)
	}
	if names := seriesNames(mem); strings.Join(names, ",") != "sum web,sum worker" {
		t.Fatalf("series = %v, want one per process, never a single blended sum", names)
	}
	for i, want := range []float64{90, 80} {
		if v := mem.Series[i].Points[0][1]; v != want {
			t.Errorf("%s = %v, want %v", mem.Series[i].Name, v, want)
		}
	}
}

// Grouping by process is what now keeps allocations from being mixed, so the
// agreement rule inside aggregateGroup no longer has a route in through the
// handler: every instance of one process shares one allocation. It stays as the
// guard that makes the reference a property of the series rather than of the
// grouping key, and is tested where it can still be reached — directly, with a
// group whose two members disagree only on the burst ceiling, which a check on
// the reference alone would wave through and draw a ceiling that is wrong for
// one of them.
func TestMetricsAggregateGroupDropsReferenceWhenTheGroupDisagrees(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    Series
	}{
		{"the requests differ", Series{Name: "web.2", process: "web", Reference: 1, Burst: 2, Points: []Point{{1000, 1}}}},
		{"only the ceilings differ", Series{Name: "web.2", process: "web", Reference: 0.5, Burst: 4, Points: []Point{{1000, 1}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Series{Name: "web.1", process: "web", Reference: 0.5, Burst: 2, Points: []Point{{1000, 1}}}
			got := aggregate([]Series{a, tc.b}, "sum")
			if len(got) != 1 {
				t.Fatalf("series = %d, want 1: both are the same process", len(got))
			}
			if got[0].Reference != 0 || got[0].Burst != 0 {
				t.Errorf("reference = %v, burst = %v, want both 0 when the group disagrees",
					got[0].Reference, got[0].Burst)
			}
		})
	}

	// And the agreeing case still multiplies, so the guard above is not simply
	// refusing to draw a line at all.
	got := aggregate([]Series{
		{Name: "web.1", process: "web", Reference: 0.5, Burst: 2, Points: []Point{{1000, 1}}},
		{Name: "web.2", process: "web", Reference: 0.5, Burst: 2, Points: []Point{{1000, 3}}},
	}, "sum")
	if len(got) != 1 || got[0].Name != "sum web" || got[0].Reference != 1 || got[0].Burst != 4 {
		t.Errorf("agreeing group = %+v, want one sum web at reference 1 and burst 4", got)
	}
}

// Issue #12, first half: a project with no explicit processes in shpyrd.yaml
// runs one web process all the same — the controller's processes() defaults to
// it — so the charts must draw its allocation rather than treating "no
// processes declared" as "nothing allocated".
func TestMetricsAllocatesTheImplicitWebProcess(t *testing.T) {
	prom, _ := newFakeProm(t,
		fakeAnswer{
			Match: "container_memory_working_set_bytes",
			Series: []fakeSeries{
				{Labels: map[string]string{"label_shpyrd_io_process": "web"}, Values: []Point{{1000, 33554432}}},
			},
		},
		fakeAnswer{
			Match: "container_cpu_usage_seconds_total",
			Series: []fakeSeries{
				{Labels: map[string]string{"label_shpyrd_io_process": "web"}, Values: []Point{{1000, 0.25}}},
			},
		},
	)
	app := metricsApp()
	app.Spec.Processes = nil // no `processes:` block, as example-go has none
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&mode=total")

	mem := chartByID(t, out, "memory")
	if len(mem.Series) != 1 {
		t.Fatalf("memory series = %+v", mem.Series)
	}
	// The default size is shared-s: 64Mi of memory, half a core.
	if mem.Series[0].Reference != 67108864 {
		t.Errorf("memory reference = %v, want 67108864 (64Mi, the default size)", mem.Series[0].Reference)
	}
	cpu := chartByID(t, out, "cpu")
	if len(cpu.Series) != 1 {
		t.Fatalf("cpu series = %+v", cpu.Series)
	}
	if cpu.Series[0].Reference != 0.5 {
		t.Errorf("cpu reference = %v, want 0.5 (the default size's CPU)", cpu.Series[0].Reference)
	}
}

// Issue #12, second half: a build pod carries shpyrd.io/app but no
// shpyrd.io/process, so a kube_pod_labels join keyed on the app label alone
// pulls it into the app's charts, where it groups under an empty process label
// and reaches the legend as a phantom "all" series. Every join must require
// the process label to be there.
//
// kube-state-metrics only exposes shpyrd.io/app and shpyrd.io/process
// (deploy/components/monitoring/values.yaml), so shpyrd.io/build is not
// available to filter on — the process label's presence is the discriminator.
func TestMetricsChartsLeaveBuildPodsOut(t *testing.T) {
	for _, tc := range []struct {
		query string
		// want is the constraint every kube_pod_labels selector must carry for
		// build pods to be out of the join.
		want string
	}{
		{"?range=1h", `label_shpyrd_io_process!=""`},
		{"?range=1h&mode=total", `label_shpyrd_io_process!=""`},
		{"?range=1h&by=instance", `label_shpyrd_io_process!=""`},
		// Naming one process already requires the label to equal it, which no
		// build pod can.
		{"?range=1h&process=web", `label_shpyrd_io_process="web"`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			prom, rec := newFakeProm(t)
			s, _ := newTestServer(t, prom, []client.Object{metricsApp()})
			getMetrics(t, s, tc.query)

			joined := 0
			for _, q := range rec.Queries() {
				if !strings.Contains(q, "kube_pod_labels") {
					continue
				}
				joined++
				if !strings.Contains(q, tc.want) {
					t.Errorf("join missing %s, so build pods count:\n%s", tc.want, q)
				}
			}
			if joined == 0 {
				t.Fatal("no query joined kube_pod_labels; the assertion above proved nothing")
			}
		})
	}
}

// In Total mode a by-process series is the sum over the process's instances,
// so its line is the sum of what they were given: the size times the
// replicas. By instance, each series is one instance and keeps one size.
func TestMetricsByProcessReferenceCountsEveryInstance(t *testing.T) {
	byProcess := []fakeSeries{
		{Labels: map[string]string{"label_shpyrd_io_process": "web"}, Values: []Point{{1000, 30}}},
		{Labels: map[string]string{"label_shpyrd_io_process": "worker"}, Values: []Point{{1000, 10}}},
	}
	prom, _ := newFakeProm(t,
		fakeAnswer{Match: "container_memory_working_set_bytes", Series: byProcess},
		fakeAnswer{Match: "container_cpu_usage_seconds_total", Series: byProcess},
	)
	app := metricsApp()
	three := int32(3)
	app.Spec.Processes["web"] = shpyrdv1.Process{Size: "shared-s", Replicas: &three}
	s, _ := newTestServer(t, prom, []client.Object{app})

	out := getMetrics(t, s, "?range=1h&mode=total")
	// shared-s is 64Mi an instance: web runs three of them, worker one.
	const shareds = 67108864.0
	want := map[string]float64{"web": 3 * shareds, "worker": shareds}
	mem := chartByID(t, out, "memory")
	if len(mem.Series) != 2 {
		t.Fatalf("memory series = %v, want web and worker", seriesNames(mem))
	}
	for _, sr := range mem.Series {
		if sr.Reference != want[sr.Name] {
			t.Errorf("memory %q reference = %v, want %v", sr.Name, sr.Reference, want[sr.Name])
		}
	}
	// The CPU follows the same count, whatever the size's CPU is.
	cpu := map[string]Series{}
	for _, sr := range chartByID(t, out, "cpu").Series {
		cpu[sr.Name] = sr
	}
	if cpu["worker"].Reference == 0 || cpu["web"].Reference != 3*cpu["worker"].Reference {
		t.Errorf("cpu references: web %v, worker %v; want web three times worker", cpu["web"].Reference, cpu["worker"].Reference)
	}
	if cpu["web"].Burst != 3*cpu["worker"].Burst {
		t.Errorf("cpu bursts: web %v, worker %v; want web three times worker", cpu["web"].Burst, cpu["worker"].Burst)
	}

	// By instance each series is one instance, measured against one size.
	prom, _ = newFakeProm(t, fakeAnswer{
		Match: "container_memory_working_set_bytes",
		Series: []fakeSeries{
			{Labels: map[string]string{"pod": "shop-web-a", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 10}}},
			{Labels: map[string]string{"pod": "shop-web-b", "label_shpyrd_io_process": "web"}, Values: []Point{{1000, 20}}},
		},
	})
	s, _ = newTestServer(t, prom, []client.Object{app}, podFor("shop", "web", "shop-web-a", 5), podFor("shop", "web", "shop-web-b", 6))
	mem = chartByID(t, getMetrics(t, s, "?range=1h&mode=total&by=instance"), "memory")
	if len(mem.Series) != 2 {
		t.Fatalf("series = %v, want two web instances", seriesNames(mem))
	}
	for _, sr := range mem.Series {
		if sr.Reference != shareds {
			t.Errorf("instance %q reference = %v, want %v: one instance, one size", sr.Name, sr.Reference, shareds)
		}
	}
}

// The hosts a project's ingress charts select are the ones it may serve
// (shpyrd-spec-004): a host that is not valid, belongs to the platform, is
// owned by another workspace, is held by another project or cannot be
// judged is left out, and the response is the same otherwise.

const entitledHost = "keep.example.net"

// ingressMatchers are the host regexes of the ingress queries the fake
// Prometheus received, unquoted.
func ingressMatchers(t *testing.T, rec *fakeRecorder) []string {
	t.Helper()
	var out []string
	for _, q := range rec.Queries() {
		if !strings.Contains(q, "nginx_ingress_controller") {
			continue
		}
		i := strings.Index(q, "host=~") + len("host=~")
		lit, err := strconv.QuotedPrefix(q[i:])
		if err != nil {
			t.Fatalf("no string literal in %q: %v", q, err)
		}
		expr, err := strconv.Unquote(lit)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, expr)
	}
	if len(out) == 0 {
		t.Fatal("no ingress query was sent")
	}
	return out
}

func matcherMatches(t *testing.T, expr, host string) bool {
	t.Helper()
	re, err := regexp.Compile("^(?:" + expr + ")$")
	if err != nil {
		t.Fatalf("matcher %q: %v", expr, err)
	}
	return re.MatchString(host)
}

// shopMetricsAt serves beta's project "shop" holding domains and returns
// what the fake Prometheus received.
func shopMetricsAt(t *testing.T, f *ownershipFixture, domains ...string) (*fakeRecorder, string) {
	t.Helper()
	prom, rec := newFakeProm(t)
	f.s.prom = prom
	shop := f.app(t, "beta", "shop")
	shop.Spec.Domains = domains
	if err := f.cr.Update(context.Background(), shop); err != nil {
		t.Fatal(err)
	}
	resp := f.beta(t, "GET", "/api/projects/shop/metrics?range=1h", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("metrics = %d %s", resp.Code, resp.Body.String())
	}
	for _, sub := range []string{"container_memory_working_set_bytes", "kube_deployment_status_replicas_available"} {
		if !rec.Queried(sub) {
			t.Errorf("the chart of %s was not queried", sub)
		}
	}
	for _, name := range []string{"alpha", "taken.example.org", "routed", "other"} {
		if strings.Contains(resp.Body.String(), name) {
			t.Errorf("the response names %q: %s", name, resp.Body.String())
		}
	}
	return rec, resp.Body.String()
}

func TestMetricsHostsLeftOut(t *testing.T) {
	cases := []struct {
		name  string
		hosts []string
	}{
		{"a not a valid hostname", []string{"bad_host.example.net", "*.example.net", "a b.example.net", "x.example.net:8443"}},
		{"b platform names", []string{"console.example.org", "platform.example.org", "auth.platform.example.org", "x.apps.example.org", betaAt, "localhost"}},
		{"c another workspace owns it", []string{"example.com", "a.b.example.com", alphaMoved}},
		{"d held by another project", []string{"taken.example.org", "routed.example.org", "other.example.net"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			rec, _ := shopMetricsAt(t, f, append([]string{entitledHost}, tc.hosts...)...)
			for _, expr := range ingressMatchers(t, rec) {
				if !matcherMatches(t, expr, entitledHost) {
					t.Errorf("%q does not hold the entitled host", expr)
				}
				for _, h := range tc.hosts {
					if matcherMatches(t, expr, canonicalHost(h)) {
						t.Errorf("%q holds %q", expr, h)
					}
				}
			}
		})
	}
}

// A host whose owner cannot be read is left out, the others stay.
func TestMetricsHostWithUnreadOwnerLeftOut(t *testing.T) {
	f := newOwnershipFixture(t)
	f.s.store = &unreadHostStore{Store: f.s.store, host: "unread.example.net"}
	rec, _ := shopMetricsAt(t, f, entitledHost, "unread.example.net")
	for _, expr := range ingressMatchers(t, rec) {
		if !matcherMatches(t, expr, entitledHost) || matcherMatches(t, expr, "unread.example.net") {
			t.Errorf("matcher %q", expr)
		}
	}
}

// When the holders cannot be listed no host is taken to be free.
func TestMetricsHostsWithUnreadHoldersLeftOut(t *testing.T) {
	f := newOwnershipFixture(t)
	f.s.apps = interceptor.NewClient(f.cr.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*networkingv1.IngressList); ok {
				return errStoreDown
			}
			return c.List(ctx, list, opts...)
		},
	})
	rec, _ := shopMetricsAt(t, f, entitledHost, "free.example.org")
	for _, expr := range ingressMatchers(t, rec) {
		for _, h := range []string{entitledHost, "free.example.org"} {
			if matcherMatches(t, expr, h) {
				t.Errorf("%q holds %q although the holders were not read", expr, h)
			}
		}
	}
}

func TestMetricsEntitledHostsAreTheMatcher(t *testing.T) {
	f := newOwnershipFixture(t)
	rec, _ := shopMetricsAt(t, f, "Zed.Example.Net.", entitledHost, "a.example.net", "zed.example.net")
	for _, expr := range ingressMatchers(t, rec) {
		if expr != `zed\.example\.net|keep\.example\.net|a\.example\.net` {
			t.Errorf("matcher = %q, want exactly the three hosts, in canonical form", expr)
		}
	}
}

// With every custom domain left out nothing is charted: not the domains and
// not another host.
func TestMetricsEveryDomainLeftOutMatchesNothing(t *testing.T) {
	f := newOwnershipFixture(t)
	rec, _ := shopMetricsAt(t, f, "example.com", "taken.example.org")
	for _, expr := range ingressMatchers(t, rec) {
		if expr != "^$" {
			t.Errorf("matcher = %q, want one that matches no host", expr)
		}
	}
}

// A project with no custom domains charts the host of its own address.
func TestMetricsStatusURLHost(t *testing.T) {
	prom, rec := newFakeProm(t)
	s, _ := newTestServer(t, prom, []client.Object{metricsApp()})
	getMetrics(t, s, "?range=1h")
	for _, expr := range ingressMatchers(t, rec) {
		if expr != `shop\.example\.test` {
			t.Errorf("matcher = %q, want the host of status.url alone", expr)
		}
	}
}

// An App whose workspace has no record is judged as the default workspace's.
func TestMetricsHostsOfAProjectWithoutAWorkspaceRecord(t *testing.T) {
	f := newOwnershipFixture(t)
	app := f.app(t, "beta", "shop").DeepCopy()
	app.Labels = map[string]string{shpyrdv1.LabelWorkspace: "ghost"}
	app.Spec.Domains = []string{"free.example.org", "example.com"} // example.com is alpha's
	got := f.s.hostsToChart(context.Background(), app)
	if strings.Join(got, ",") != "free.example.org" {
		t.Errorf("hosts = %v, want the free one alone", got)
	}
}

// unreadHostStore fails the ownership lookup of one host.
type unreadHostStore struct {
	store.Store
	host string
}

func (u *unreadHostStore) WorkspaceByAddress(ctx context.Context, address string) (*store.Workspace, error) {
	if address == u.host {
		return nil, errStoreDown
	}
	return u.Store.WorkspaceByAddress(ctx, address)
}

// Every entitled host is charted, however many the project holds.
func TestMetricsChartsEveryEntitledHost(t *testing.T) {
	f := newOwnershipFixture(t)
	const n = 150
	hosts := make([]string, n)
	for i := range hosts {
		hosts[i] = "h" + strconv.Itoa(i) + ".example.net"
	}
	rec, _ := shopMetricsAt(t, f, hosts...)
	for _, expr := range ingressMatchers(t, rec) {
		if got := strings.Count(expr, "|") + 1; got != n {
			t.Fatalf("matcher holds %d hosts, want %d", got, n)
		}
		for _, h := range hosts {
			if !matcherMatches(t, expr, h) {
				t.Errorf("%q is missing from the matcher", h)
			}
		}
	}
}
