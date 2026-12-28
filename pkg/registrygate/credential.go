// Package registrygate limits what a project's credential reaches on the
// platform registry (shpyrd-spec-012): its own repositories, and the shared
// ones to read. The registry itself has no rule by repository; the gate runs
// beside it, in its pod, and every request goes through it.
package registrygate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
)

// userPrefix begins the user name of every project's credential. What
// follows is the project's repositories.
const userPrefix = "project."

// MinKey is the least length of a signing key, in bytes.
const MinKey = 32

var errKey = errors.New("the key of the projects' registry credentials is missing or too short")

// Credential makes the credential of the project with these repositories: a
// name that carries them and the password that proves the platform wrote it.
func Credential(key []byte, rec imagescope.Record) (user, password string, err error) {
	if len(key) < MinKey {
		return "", "", errKey
	}
	if got, err := imagescope.Decode(rec.Encode()); err != nil || got != rec {
		return "", "", errors.New("the project's repositories cannot be written in a credential")
	}
	user = userPrefix + base64.RawURLEncoding.EncodeToString([]byte(rec.Encode()))
	return user, sign(key, user), nil
}

func sign(key []byte, user string) string {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte("shpyrd-registry-v1/" + user))
	return hex.EncodeToString(h.Sum(nil))
}

// IsProject says the user name is a project's, whether or not it is genuine.
func IsProject(user string) bool { return strings.HasPrefix(user, userPrefix) }

// verify is the repositories of a genuine credential.
func verify(keys [][]byte, user, password string) (imagescope.Record, bool) {
	genuine := false
	for _, key := range keys {
		if len(key) >= MinKey && hmac.Equal([]byte(sign(key, user)), []byte(password)) {
			genuine = true
		}
	}
	if !genuine {
		return imagescope.Record{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(user, userPrefix))
	if err != nil {
		return imagescope.Record{}, false
	}
	rec, err := imagescope.Decode(string(raw))
	return rec, err == nil
}
