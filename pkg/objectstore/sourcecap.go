package objectstore

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
)

// SameSourceHost says a source's URL has the address of the platform's own
// store, base, however it is written. A URL that cannot be read has none.
func SameSourceHost(raw, base string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	b, err := url.Parse(base)
	return err == nil && sourceHost(u) == sourceHost(b)
}

// sourceHost is a URL's host as one name: a Service of the cluster answers
// at its short name and with the cluster's domain, in any letter case.
func sourceHost(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if short, ok := strings.CutSuffix(host, ".svc.cluster.local"); ok {
		return short + ".svc"
	}
	return host
}

// SourceCapability grants read access to one immutable archive. The key stays
// in the control plane; callers only receive the resulting object capability.
func SourceCapability(key []byte, name string) string {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte("shpyrd-source-v1/" + name))
	return hex.EncodeToString(h.Sum(nil))
}
