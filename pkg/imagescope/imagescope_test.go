package imagescope

import "testing"

const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestClassify(t *testing.T) {
	own := []string{"10.96.0.50:5000/apps/k1/p1", "10.96.0.50:5000/build-cache/k1/p1"}
	for _, tc := range []struct {
		name, registry, ref string
		on, within          bool
	}{
		{"bare", "10.96.0.50:5000", "10.96.0.50:5000/apps/k1/p1", true, true},
		{"tag", "10.96.0.50:5000", "10.96.0.50:5000/apps/k1/p1:v1", true, true},
		{"digest", "10.96.0.50:5000", "10.96.0.50:5000/apps/k1/p1" + digest, true, true},
		{"tag and digest", "10.96.0.50:5000", "10.96.0.50:5000/apps/k1/p1:v1" + digest, true, true},
		{"under", "10.96.0.50:5000", "10.96.0.50:5000/apps/k1/p1/builder:b1", true, true},
		{"other project", "10.96.0.50:5000", "10.96.0.50:5000/apps/k2/p2" + digest, true, false},
		{"other project tag", "10.96.0.50:5000", "10.96.0.50:5000/apps/k2/p2:v1", true, false},
		{"prefix is not under", "10.96.0.50:5000", "10.96.0.50:5000/apps/k1/p10" + digest, true, false},
		{"other host", "10.96.0.50:5000", "ghcr.io/acme/app:1", false, false},
		{"hub name", "10.96.0.50:5000", "nginx", false, false},
		{"other port", "10.96.0.50:5000", "10.96.0.50:5001/apps/k1/p1", false, false},
		{"host case", "Registry.Example:5000", "REGISTRY.example:5000/apps/k1/p2:1", true, false},
		{"unreadable on host", "10.96.0.50:5000", "10.96.0.50:5000/apps/../k2/p2", true, false},
		{"upper path", "10.96.0.50:5000", "10.96.0.50:5000/Apps/K2/P2", true, false},
		{"no registry", "", "10.96.0.50:5000/apps/k2/p2", false, false},
	} {
		repos := own
		if tc.name == "host case" {
			repos = []string{"registry.example:5000/apps/k1/p1"}
		}
		on, within := Classify(tc.registry, tc.ref, repos)
		if on != tc.on || within != tc.within {
			t.Errorf("%s: Classify(%q) = %v, %v; want %v, %v", tc.name, tc.ref, on, within, tc.on, tc.within)
		}
	}
}

func TestClassifyRegistryWithPath(t *testing.T) {
	reg := "gru.ocir.io/ns"
	own := []string{"gru.ocir.io/ns/apps/k1/p1"}
	for ref, want := range map[string][2]bool{
		"gru.ocir.io/ns/apps/k1/p1":          {true, true},
		"GRU.ocir.io/ns/apps/k1/p1:2":        {true, true},
		"gru.ocir.io/ns/apps/k1/p1" + digest: {true, true},
		"gru.ocir.io/ns/apps/k2/p2" + digest: {true, false},
		"gru.ocir.io/other-ns/apps/k1/p1":    {true, false},
		"docker.io/library/nginx":            {false, false},
	} {
		on, within := Classify(reg, ref, own)
		if on != want[0] || within != want[1] {
			t.Errorf("Classify(%q) = %v, %v; want %v", ref, on, within, want)
		}
	}
}

func TestScope(t *testing.T) {
	s := Scope{Registry: "10.96.0.50:5000", Record: NewRecord("k1", "p1")}
	if !s.Runs("10.96.0.50:5000/shpyrd/builder:1") || s.Owns("10.96.0.50:5000/shpyrd/builder:1") {
		t.Error("the shared repository is run but not owned")
	}
	if !s.Runs("10.96.0.50:5000/apps/k1/p1"+digest) || s.Runs("10.96.0.50:5000/apps/k2/p1"+digest) || !s.Runs("quay.io/x/y") {
		t.Error("own and other hosts are run, other repositories are not")
	}
}

func TestRecord(t *testing.T) {
	r := NewRecord("k1", "p1")
	got, err := Decode(r.Encode())
	if err != nil || got != r {
		t.Fatalf("Decode(Encode) = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "apps/k1/p1", "apps/../x,y", "A/b,c/d", "a,b,c"} {
		if _, err := Decode(bad); err == nil {
			t.Errorf("Decode(%q) succeeded", bad)
		}
	}
	if !r.Overlaps(NewRecord("k1", "p1")) || r.Overlaps(NewRecord("k1", "p2")) {
		t.Error("Overlaps")
	}
}
