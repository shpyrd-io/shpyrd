// Package buildpush uploads one image from a build's output, an OCI image
// layout directory, to the repository and tag its caller names.
//
// The output of a build is read as data: only regular files inside the
// layout are opened, every blob is checked against the digest and size its
// descriptor declares before anything is sent, metadata is read within fixed
// bounds, and the destination comes from the caller alone.
package buildpush

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	// MaxMetadataBytes bounds each index.json, manifest, index and config.
	MaxMetadataBytes = 4 << 20
	// MaxDescriptors bounds the number of distinct descriptors in one image.
	MaxDescriptors = 4096
	// maxIndexDepth bounds how deep image indexes nest.
	maxIndexDepth = 4

	mediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// layout is an OCI image layout directory opened for reading.
type layout struct {
	root *os.Root
}

func openLayout(dir string) (*layout, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &layout{root: root}, nil
}

func (l *layout) close() { _ = l.root.Close() }

// open opens the file at the slash-separated relative name. Every component
// must be a real directory and the file a regular file: links are refused.
func (l *layout) open(name string) (*os.File, error) {
	if !fs.ValidPath(name) || name == "." {
		return nil, fmt.Errorf("invalid path %q", name)
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		p := path.Join(parts[:i+1]...)
		fi, err := l.root.Lstat(p)
		if err != nil {
			return nil, err
		}
		last := i == len(parts)-1
		switch {
		case last && !fi.Mode().IsRegular():
			return nil, fmt.Errorf("%s is not a regular file", name)
		case !last && !fi.IsDir():
			return nil, fmt.Errorf("%s is not a directory", p)
		}
	}
	f, err := l.root.Open(name)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// readBounded reads the whole file, failing if it is larger than limit.
func (l *layout) readBounded(name string, limit int64) ([]byte, error) {
	f, err := l.open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	return b, nil
}

func blobName(d digest.Digest) (string, error) {
	if err := d.Validate(); err != nil {
		return "", fmt.Errorf("invalid digest %q", string(d))
	}
	if d.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("unsupported digest algorithm %q", d.Algorithm())
	}
	return "blobs/sha256/" + d.Encoded(), nil
}

// openBlob opens the blob a descriptor names.
func (l *layout) openBlob(d ocispec.Descriptor) (*os.File, error) {
	name, err := blobName(d.Digest)
	if err != nil {
		return nil, err
	}
	if d.Size < 0 {
		return nil, fmt.Errorf("invalid size for %s", d.Digest)
	}
	f, err := l.open(name)
	if err != nil {
		return nil, fmt.Errorf("blob %s: %w", d.Digest, err)
	}
	return f, nil
}

// verifyBlob reads the whole blob and checks its size and digest.
func (l *layout) verifyBlob(d ocispec.Descriptor) error {
	f, err := l.openBlob(d)
	if err != nil {
		return err
	}
	defer f.Close()
	h := d.Digest.Algorithm().Hash()
	n, err := io.Copy(h, io.LimitReader(f, d.Size+1))
	if err != nil {
		return fmt.Errorf("blob %s: %w", d.Digest, err)
	}
	return checkRead(d, n, digest.NewDigest(d.Digest.Algorithm(), h))
}

func checkRead(d ocispec.Descriptor, n int64, got digest.Digest) error {
	if n != d.Size {
		return fmt.Errorf("blob %s: size is not the declared %d", d.Digest, d.Size)
	}
	if got != d.Digest {
		return fmt.Errorf("blob %s: content does not match its digest", d.Digest)
	}
	return nil
}

// metadata reads and verifies a manifest, index or config.
func (l *layout) metadata(d ocispec.Descriptor) ([]byte, error) {
	if d.Size < 0 || d.Size > MaxMetadataBytes {
		return nil, fmt.Errorf("blob %s: metadata larger than %d bytes", d.Digest, MaxMetadataBytes)
	}
	name, err := blobName(d.Digest)
	if err != nil {
		return nil, err
	}
	b, err := l.readBounded(name, d.Size)
	if err != nil {
		return nil, fmt.Errorf("blob %s: %w", d.Digest, err)
	}
	if err := checkRead(d, int64(len(b)), d.Digest.Algorithm().FromBytes(b)); err != nil {
		return nil, err
	}
	return b, nil
}

func isManifest(mt string) bool {
	return mt == ocispec.MediaTypeImageManifest || mt == mediaTypeDockerManifest
}

func isIndex(mt string) bool {
	return mt == ocispec.MediaTypeImageIndex || mt == mediaTypeDockerManifestList
}

// image is a verified image: its root descriptor and the descriptors each
// node of the graph refers to.
type image struct {
	root       ocispec.Descriptor
	successors map[digest.Digest][]ocispec.Descriptor
}

// readImage reads the layout's single image and verifies every blob it
// refers to. Nothing is sent anywhere.
func (l *layout) readImage() (*image, error) {
	b, err := l.readBounded("oci-layout", MaxMetadataBytes)
	if err != nil {
		return nil, fmt.Errorf("oci-layout: %w", err)
	}
	var lay ocispec.ImageLayout
	if err := json.Unmarshal(b, &lay); err != nil || lay.Version != ocispec.ImageLayoutVersion {
		return nil, errors.New("oci-layout: not an image layout version 1.0.0")
	}
	b, err = l.readBounded("index.json", MaxMetadataBytes)
	if err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	var top ocispec.Index
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	switch len(top.Manifests) {
	case 0:
		return nil, errors.New("the output names no image")
	case 1:
	default:
		return nil, fmt.Errorf("the output names %d images, want exactly one", len(top.Manifests))
	}
	img := &image{root: top.Manifests[0], successors: map[digest.Digest][]ocispec.Descriptor{}}
	if !isManifest(img.root.MediaType) && !isIndex(img.root.MediaType) {
		return nil, fmt.Errorf("the image has unsupported media type %q", img.root.MediaType)
	}
	if err := l.walk(img, img.root, 0, map[digest.Digest]bool{}); err != nil {
		return nil, err
	}
	return img, nil
}

func (l *layout) walk(img *image, d ocispec.Descriptor, depth int, seen map[digest.Digest]bool) error {
	if seen[d.Digest] {
		return nil
	}
	if len(seen) >= MaxDescriptors {
		return fmt.Errorf("the image has more than %d blobs", MaxDescriptors)
	}
	seen[d.Digest] = true
	switch {
	case isManifest(d.MediaType):
		b, err := l.metadata(d)
		if err != nil {
			return err
		}
		var m ocispec.Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("manifest %s: %w", d.Digest, err)
		}
		// Only the config and the layers are parts of the image; a subject
		// is a descriptor in the registry, not a blob of this output.
		kids := append([]ocispec.Descriptor{m.Config}, m.Layers...)
		img.successors[d.Digest] = kids
		for i, k := range kids {
			if err := checkBlobDescriptor(k); err != nil {
				return err
			}
			if seen[k.Digest] {
				continue
			}
			if len(seen) >= MaxDescriptors {
				return fmt.Errorf("the image has more than %d blobs", MaxDescriptors)
			}
			seen[k.Digest] = true
			if i == 0 {
				_, err = l.metadata(k)
			} else {
				err = l.verifyBlob(k)
			}
			if err != nil {
				return err
			}
		}
	case isIndex(d.MediaType):
		if depth >= maxIndexDepth {
			return errors.New("image indexes nest too deeply")
		}
		b, err := l.metadata(d)
		if err != nil {
			return err
		}
		var ix ocispec.Index
		if err := json.Unmarshal(b, &ix); err != nil {
			return fmt.Errorf("index %s: %w", d.Digest, err)
		}
		if len(ix.Manifests) == 0 {
			return fmt.Errorf("index %s: it names no image", d.Digest)
		}
		img.successors[d.Digest] = ix.Manifests
		for _, k := range ix.Manifests {
			if !isManifest(k.MediaType) && !isIndex(k.MediaType) {
				return fmt.Errorf("index %s: unsupported media type %q", d.Digest, k.MediaType)
			}
			if err := checkBlobDescriptor(k); err != nil {
				return err
			}
			if err := l.walk(img, k, depth+1, seen); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("blob %s: unsupported media type %q", d.Digest, d.MediaType)
	}
	return nil
}

func checkBlobDescriptor(d ocispec.Descriptor) error {
	if _, err := blobName(d.Digest); err != nil {
		return err
	}
	if d.Size < 0 {
		return fmt.Errorf("invalid size for %s", d.Digest)
	}
	return nil
}
