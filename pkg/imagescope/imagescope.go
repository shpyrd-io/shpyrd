// Package imagescope is the rule for which images a project may run from the
// platform registry: only images of its own repositories, and of the
// repositories the platform publishes for every project's builds. Images on
// any other registry host are not judged.
//
// The API judges what a person asks for and the controller judges every App
// whatever wrote it; both call Classify, so the two cannot disagree on what a
// reference names.
package imagescope

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// AnnotationRepositories is the annotation of a project's Namespace that
// records its own repositories: the repository its builds are pushed to and
// its build cache repository, as paths on the registry, separated by a
// comma. The platform writes it when it creates the namespace, or once for
// a namespace that has none; nothing derived from the App changes it after.
const AnnotationRepositories = "shpyrd.io/image-repositories"

// SharedRepositories are the repositories, as paths on the platform
// registry, that the platform publishes for every project's builds.
var SharedRepositories = []string{"shpyrd/builder"}

// ImagePath is the path of the repository the builds of a project are pushed
// to; workspaceKey is the workspace's id in its short form, name the App's
// name.
func ImagePath(workspaceKey, name string) string {
	return "apps/" + workspaceKey + "/" + name
}

// CachePath is the path of a project's build cache repository.
func CachePath(workspaceKey, name string) string {
	return "build-cache/" + workspaceKey + "/" + name
}

// Record is what a Namespace records of a project's own repositories.
type Record struct {
	// Image is the path of the repository builds are pushed to; the
	// repositories under it are the project's too.
	Image string
	// Cache is the path of the build cache repository.
	Cache string
}

// NewRecord records the repositories of the project of that workspace and
// name.
func NewRecord(workspaceKey, name string) Record {
	return Record{Image: ImagePath(workspaceKey, name), Cache: CachePath(workspaceKey, name)}
}

// Encode is the value of AnnotationRepositories.
func (r Record) Encode() string { return r.Image + "," + r.Cache }

// ErrRecord is a record that does not read as one.
var ErrRecord = errors.New("the repositories recorded for the project cannot be read")

var pathPart = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)

// validPath says a recorded path is a repository path.
func validPath(p string) bool {
	if p == "" {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if !pathPart.MatchString(part) {
			return false
		}
	}
	return true
}

// Decode reads the value of AnnotationRepositories.
func Decode(v string) (Record, error) {
	image, cache, ok := strings.Cut(v, ",")
	if !ok || !validPath(image) || !validPath(cache) {
		return Record{}, ErrRecord
	}
	return Record{Image: image, Cache: cache}, nil
}

// WorkspaceKey is the key of the workspace the record was made in, "" when
// the repository is not one ImagePath gives. It is the workspace a
// namespace belongs to as the platform recorded it, once.
func (r Record) WorkspaceKey() string {
	parts := strings.Split(r.Image, "/")
	if len(parts) != 3 || parts[0] != "apps" {
		return ""
	}
	return parts[1]
}

// Overlaps says two records name a repository in common, or one under the
// other: a record is never given to a second namespace.
func (r Record) Overlaps(o Record) bool {
	for _, a := range []string{r.Image, r.Cache} {
		for _, b := range []string{o.Image, o.Cache} {
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return true
			}
		}
	}
	return false
}

// Scope is what one project may run from the platform registry.
type Scope struct {
	// Registry is the platform registry as configured: a host, with a port
	// and a path when it has them.
	Registry string
	// CacheRegistry is where the build cache of projects is kept, when it
	// is a registry.
	CacheRegistry string
	// Record is the project's own repositories.
	Record Record
}

// Own is the project's own repositories, with their registry.
func (s Scope) Own() []string {
	var out []string
	for _, reg := range []string{s.Registry, s.CacheRegistry} {
		if reg == "" {
			continue
		}
		for _, p := range []string{s.Record.Image, s.Record.Cache} {
			out = append(out, reg+"/"+p)
		}
	}
	return out
}

// Shared is the platform's shared repositories, with their registry.
func (s Scope) Shared() []string {
	var out []string
	for _, p := range SharedRepositories {
		out = append(out, s.Registry+"/"+p)
	}
	return out
}

// Runs says the project may run the image: it is on another registry host,
// or in one of the project's own or the shared repositories.
func (s Scope) Runs(ref string) bool {
	on, within := Classify(s.Registry, ref, append(s.Own(), s.Shared()...))
	return !on || within
}

// Owns says the image is on another registry host, or in one of the
// project's own repositories.
func (s Scope) Owns(ref string) bool {
	on, within := Classify(s.Registry, ref, s.Own())
	return !on || within
}

// ImageRepository is the repository builds are pushed to, with its
// registry.
func (s Scope) ImageRepository() string { return s.Registry + "/" + s.Record.Image }

// Allowed is the sentence that says which images a project may run, for the
// refusals of the API and the status of an App.
func (s Scope) Allowed() string {
	return fmt.Sprintf("a project may run, from the platform registry, only images of its own repository (%s) and of the shared repositories; use such an image, an image from another registry, or build from source", s.ImageRepository())
}

// Classify says whether the image reference is on the platform registry, and
// whether it is within one of the repositories, each given with its
// registry. The registry is judged by its host: every reference on that
// host is on the platform registry, whatever the path the registry is
// configured with. A reference is judged without its tag or digest and with
// the host in lower case, so the answer is the same however it is spelled.
// A reference that cannot be read but names the registry's host is on the
// registry and within nothing.
func Classify(registry, ref string, repositories []string) (onRegistry, within bool) {
	host := hostOf(registry)
	if host == "" {
		return false, false
	}
	refHost, repo, ok := split(ref)
	if !ok {
		return strings.Contains(strings.ToLower(ref), host), false
	}
	if refHost != host {
		return false, false
	}
	for _, r := range repositories {
		rh, rr, ok := split(r)
		if !ok || rh != host {
			continue
		}
		if repo == rr || strings.HasPrefix(repo, rr+"/") {
			return true, true
		}
	}
	return true, false
}

// hostOf is the lower-case host (with its port) of a registry as
// configured.
func hostOf(registry string) string {
	h, _, _ := strings.Cut(registry, "/")
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// split takes "host[:port]/path[:tag][@digest]" apart into the lower-case
// host and the repository path, and says whether the path is a repository
// path. A reference whose first part is not a host (a Docker Hub name) has
// the host "docker.io".
func split(ref string) (host, repo string, ok bool) {
	if ref == "" || strings.ContainsAny(ref, " \t\r\n\x00") || strings.Contains(ref, "://") {
		return "", "", false
	}
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	first, rest, hasRest := strings.Cut(ref, "/")
	if !hasRest || !(strings.ContainsAny(first, ".:") || first == "localhost") {
		host, rest = "docker.io", ref
	} else {
		host = strings.TrimSuffix(strings.ToLower(first), ".")
	}
	if i := strings.LastIndex(rest, ":"); i >= 0 && !strings.Contains(rest[i:], "/") {
		rest = rest[:i]
	}
	repo = strings.ToLower(rest)
	if !validPath(repo) {
		return host, "", false
	}
	return host, repo, true
}
