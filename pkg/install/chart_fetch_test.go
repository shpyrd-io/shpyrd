package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/shpyrd-io/shpyrd/pkg/kube"
)

type stepLog struct {
	nopReporter
	mu    sync.Mutex
	steps []string
}

func (s *stepLog) Step(c, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steps = append(s.steps, c+": "+msg)
}

func (s *stepLog) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.steps, "\n")
}

func writeTestChart(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func fetchEngine(rep Reporter, h *helmClient) *Engine {
	return &Engine{rep: rep, helm: h, tree: fstest.MapFS{}, vars: map[string]string{}, profile: &Profile{Name: "test"}}
}

// A fetch that fails some tries and then answers goes on as before, and
// says that it tried again.
func TestChartFetchTriesAgainThenSucceeds(t *testing.T) {
	chartDir := writeTestChart(t)
	var calls atomic.Int32
	rep := &stepLog{}
	e := fetchEngine(rep, &helmClient{
		fetchTries: 4, fetchPause: time.Millisecond,
		fetch: func(*HelmSpec) (string, error) {
			if calls.Add(1) < 3 {
				return "", errors.New("download interrupted")
			}
			return chartDir, nil
		},
	})
	c := &Component{Name: "demo", Helm: &HelmSpec{Chart: "demo", Version: "0.1.0"}}
	ch, _, err := e.chartAndValues(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Name() != "demo" || calls.Load() != 3 {
		t.Errorf("chart %q after %d tries, want demo after 3", ch.Name(), calls.Load())
	}
	if got := strings.Count(rep.text(), "trying again"); got != 2 {
		t.Errorf("said %d times it would try again, want 2:\n%s", got, rep.text())
	}
}

// A chart fetched at the first try is not tried twice and nothing is said.
func TestChartFetchAtTheFirstTryIsQuiet(t *testing.T) {
	chartDir := writeTestChart(t)
	var calls atomic.Int32
	rep := &stepLog{}
	e := fetchEngine(rep, &helmClient{fetch: func(*HelmSpec) (string, error) { calls.Add(1); return chartDir, nil }})
	c := &Component{Name: "demo", Helm: &HelmSpec{Chart: "demo", Version: "0.1.0"}}
	if _, _, err := e.chartAndValues(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || rep.text() != "" {
		t.Errorf("%d calls, said %q", calls.Load(), rep.text())
	}
}

// A fetch that always fails ends with its error after the fixed number of
// tries.
func TestChartFetchGivesUpAfterTheTries(t *testing.T) {
	var calls atomic.Int32
	e := fetchEngine(&stepLog{}, &helmClient{
		fetchTries: 3, fetchPause: time.Millisecond,
		fetch: func(*HelmSpec) (string, error) { calls.Add(1); return "", errors.New("boom") },
	})
	c := &Component{Name: "demo", Helm: &HelmSpec{Chart: "demo", Version: "0.1.0"}}
	_, _, err := e.chartAndValues(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "boom") || calls.Load() != 3 {
		t.Fatalf("err %v after %d tries, want boom after 3", err, calls.Load())
	}
}

// A download that never answers is abandoned after the fetch timeout, and
// at once when the context ends.
func TestChartFetchThatStallsIsBounded(t *testing.T) {
	stall := make(chan struct{})
	defer close(stall)
	h := &helmClient{fetchTimeout: 20 * time.Millisecond, fetch: func(*HelmSpec) (string, error) { <-stall; return "", nil }}
	spec := &HelmSpec{Chart: "demo", Version: "1"}
	if _, err := h.locateChart(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("stalled fetch: %v", err)
	}
	h.fetchTimeout = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.locateChart(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled fetch: %v", err)
	}
}

// When a component's chart cannot be fetched at all, the install returns
// its error although another component of the runlevel is still being
// installed.
func TestApplyReturnsWhenAChartCannotBeFetchedWhileAnotherComponentIsInFlight(t *testing.T) {
	inFlight := make(chan struct{})
	hooks["test-in-flight"] = func(ctx context.Context, _ *Engine, _ *Component) error {
		close(inFlight)
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { delete(hooks, "test-in-flight") })

	var calls atomic.Int32
	h := &helmClient{
		fetchTries: 3, fetchPause: time.Millisecond,
		fetch: func(*HelmSpec) (string, error) {
			<-inFlight
			calls.Add(1)
			return "", errors.New("download refused")
		},
	}
	cs := fake.NewClientset()
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), meta.RESTScopeRoot)
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	dyn.PrependReactor("patch", "namespaces", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := &unstructured.Unstructured{}
		return true, obj, json.Unmarshal(action.(ktesting.PatchAction).GetPatch(), &obj.Object)
	})
	k := &kube.Client{Kube: cs, Mapper: mapper, Dynamic: dyn, Namespace: "shpyrd-system"}
	e := &Engine{
		kube: k, rep: &stepLog{}, helm: h, tree: fstest.MapFS{}, applier: &applier{kube: k},
		vars:    map[string]string{VarSystemNS: "shpyrd-system"},
		profile: &Profile{Name: "test", Runlevels: []Runlevel{{Name: "rc0", Components: []string{"charted", "waiting"}}}},
		components: map[string]*Component{
			"charted": {Name: "charted", Helm: &HelmSpec{Chart: "demo", Version: "1", Release: "demo"}, Timeout: metav1Duration{Duration: time.Minute}},
			"waiting": {Name: "waiting", Hooks: []string{"test-in-flight"}, Timeout: metav1Duration{Duration: time.Minute}},
		},
	}
	done := make(chan error, 1)
	go func() { done <- e.Apply(context.Background()) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "download refused") {
			t.Fatalf("Apply: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Apply did not return")
	}
	if calls.Load() != 3 {
		t.Errorf("%d tries, want 3", calls.Load())
	}
}
