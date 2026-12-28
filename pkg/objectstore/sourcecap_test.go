package objectstore

import "testing"

// The platform's own store is one address however it is written.
func TestSameSourceHost(t *testing.T) {
	const base = "http://shpyrd-server.shpyrd-system.svc:8082"
	for raw, want := range map[string]bool{
		"http://shpyrd-server.shpyrd-system.svc:8082/sources/x":                true,
		"http://SHPYRD-server.Shpyrd-System.svc:8082/sources/x":                true,
		"http://shpyrd-server.shpyrd-system.svc.:8082/sources/x":               true,
		"http://shpyrd-server.shpyrd-system.svc.cluster.local:8082/sources/x":  true,
		"http://shpyrd-server.shpyrd-system.svc.cluster.local.:8082/sources/x": true,
		"http://shpyrd-server.shpyrd-system.svc/sources/x":                     true,
		"http://shpyrd-server.other.svc:8082/sources/x":                        false,
		"https://example.com/shpyrd-server.shpyrd-system.svc":                  false,
		"http://a b/": false,
		"":            false,
	} {
		if got := SameSourceHost(raw, base); got != want {
			t.Errorf("%q: %v, want %v", raw, got, want)
		}
	}
}
