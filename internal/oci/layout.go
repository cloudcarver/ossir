package oci

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	digest "github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	dockerManifestV2     = "application/vnd.docker.distribution.manifest.v2+json"
	dockerManifestListV2 = "application/vnd.docker.distribution.manifest.list.v2+json"
)

type LocalLayout struct {
	root  string
	index ociv1.Index
}

func OpenLayout(root string) (*LocalLayout, error) {
	if root == "" {
		return nil, fmt.Errorf("layout path is required")
	}

	layoutPath := filepath.Join(root, ociv1.ImageLayoutFile)
	if _, err := os.Stat(layoutPath); err != nil {
		return nil, fmt.Errorf("invalid oci layout: %w", err)
	}

	indexBytes, err := os.ReadFile(filepath.Join(root, ociv1.ImageIndexFile))
	if err != nil {
		return nil, err
	}

	var index ociv1.Index
	if err := json.Unmarshal(indexBytes, &index); err != nil {
		return nil, fmt.Errorf("parse index.json: %w", err)
	}

	return &LocalLayout{
		root:  root,
		index: index,
	}, nil
}

func (l *LocalLayout) SelectDescriptor(sourceRef, fallbackTag, sourceDigest string) (ociv1.Descriptor, error) {
	if sourceDigest != "" {
		dgst := digest.Digest(sourceDigest)
		if err := dgst.Validate(); err != nil {
			return ociv1.Descriptor{}, fmt.Errorf("invalid source digest %q: %w", sourceDigest, err)
		}
		for _, descriptor := range l.index.Manifests {
			if descriptor.Digest == dgst {
				return descriptor, nil
			}
		}
		return ociv1.Descriptor{}, fmt.Errorf("digest %s not found in layout index", dgst)
	}

	if sourceRef != "" {
		return l.selectByRef(sourceRef)
	}

	if fallbackTag != "" {
		if descriptor, err := l.selectByRef(fallbackTag); err == nil {
			return descriptor, nil
		}
	}

	if len(l.index.Manifests) == 1 {
		return l.index.Manifests[0], nil
	}

	return ociv1.Descriptor{}, fmt.Errorf("layout has %d top-level descriptors, use --source-ref or --source-digest (%s)", len(l.index.Manifests), strings.Join(l.availableReferences(), ", "))
}

func (l *LocalLayout) BlobPath(dgst digest.Digest) string {
	return filepath.Join(l.root, "blobs", dgst.Algorithm().String(), dgst.Encoded())
}

func (l *LocalLayout) ReadBlob(dgst digest.Digest) ([]byte, error) {
	return os.ReadFile(l.BlobPath(dgst))
}

func (l *LocalLayout) Collect(root ociv1.Descriptor) ([]ociv1.Descriptor, error) {
	seen := make(map[digest.Digest]struct{})
	var out []ociv1.Descriptor

	var walk func(ociv1.Descriptor) error
	walk = func(desc ociv1.Descriptor) error {
		if err := desc.Digest.Validate(); err != nil {
			return fmt.Errorf("invalid descriptor digest %q: %w", desc.Digest, err)
		}
		if _, ok := seen[desc.Digest]; ok {
			return nil
		}

		var (
			data       []byte
			normalized ociv1.Descriptor
			err        error
		)
		if desc.MediaType == "" || isIndexMediaType(desc.MediaType) || isManifestMediaType(desc.MediaType) {
			data, err = l.ReadBlob(desc.Digest)
			if err != nil {
				return fmt.Errorf("read blob %s: %w", desc.Digest, err)
			}
			normalized, err = normalizeDescriptor(desc, data)
		} else {
			normalized, err = normalizeFileDescriptor(desc, l.BlobPath(desc.Digest))
		}
		if err != nil {
			return err
		}

		seen[normalized.Digest] = struct{}{}
		out = append(out, normalized)

		switch {
		case isIndexMediaType(normalized.MediaType):
			var index ociv1.Index
			if err := json.Unmarshal(data, &index); err != nil {
				return fmt.Errorf("decode index %s: %w", normalized.Digest, err)
			}
			for _, child := range index.Manifests {
				if err := walk(child); err != nil {
					return err
				}
			}
		case isManifestMediaType(normalized.MediaType):
			var manifest ociv1.Manifest
			if err := json.Unmarshal(data, &manifest); err != nil {
				return fmt.Errorf("decode manifest %s: %w", normalized.Digest, err)
			}
			if manifest.Config.Digest != "" {
				if err := walk(manifest.Config); err != nil {
					return err
				}
			}
			for _, layer := range manifest.Layers {
				if err := walk(layer); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := walk(root); err != nil {
		return nil, err
	}
	return out, nil
}

func (l *LocalLayout) selectByRef(ref string) (ociv1.Descriptor, error) {
	var matches []ociv1.Descriptor
	for _, descriptor := range l.index.Manifests {
		if descriptor.Annotations[ociv1.AnnotationRefName] == ref {
			matches = append(matches, descriptor)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return ociv1.Descriptor{}, fmt.Errorf("reference %q is ambiguous in layout index", ref)
	}
	return ociv1.Descriptor{}, fmt.Errorf("reference %q not found in layout index", ref)
}

func (l *LocalLayout) availableReferences() []string {
	refs := make([]string, 0, len(l.index.Manifests))
	for _, descriptor := range l.index.Manifests {
		if ref := descriptor.Annotations[ociv1.AnnotationRefName]; ref != "" {
			refs = append(refs, ref)
		} else {
			refs = append(refs, descriptor.Digest.String())
		}
	}
	sort.Strings(refs)
	return refs
}

func normalizeDescriptor(desc ociv1.Descriptor, data []byte) (ociv1.Descriptor, error) {
	if desc.Digest == "" {
		return ociv1.Descriptor{}, fmt.Errorf("descriptor digest is required")
	}

	if actual := digest.FromBytes(data); actual != desc.Digest {
		return ociv1.Descriptor{}, fmt.Errorf("blob %s digest mismatch: computed %s", desc.Digest, actual)
	}

	if desc.Size != 0 && desc.Size != int64(len(data)) {
		return ociv1.Descriptor{}, fmt.Errorf("blob %s size mismatch: descriptor=%d actual=%d", desc.Digest, desc.Size, len(data))
	}
	desc.Size = int64(len(data))

	if desc.MediaType == "" {
		mediaType, err := inferManifestMediaType(data)
		if err != nil {
			return ociv1.Descriptor{}, fmt.Errorf("blob %s missing mediaType and could not be inferred", desc.Digest)
		}
		desc.MediaType = mediaType
	}

	return desc, nil
}

func normalizeFileDescriptor(desc ociv1.Descriptor, path string) (ociv1.Descriptor, error) {
	if desc.Digest == "" {
		return ociv1.Descriptor{}, fmt.Errorf("descriptor digest is required")
	}

	file, err := os.Open(path)
	if err != nil {
		return ociv1.Descriptor{}, fmt.Errorf("read blob %s: %w", desc.Digest, err)
	}
	actual, readErr := digest.FromReader(file)
	info, statErr := file.Stat()
	closeErr := file.Close()
	if readErr != nil {
		return ociv1.Descriptor{}, fmt.Errorf("read blob %s: %w", desc.Digest, readErr)
	}
	if statErr != nil {
		return ociv1.Descriptor{}, fmt.Errorf("stat blob %s: %w", desc.Digest, statErr)
	}
	if closeErr != nil {
		return ociv1.Descriptor{}, fmt.Errorf("close blob %s: %w", desc.Digest, closeErr)
	}
	if actual != desc.Digest {
		return ociv1.Descriptor{}, fmt.Errorf("blob %s digest mismatch: computed %s", desc.Digest, actual)
	}
	if desc.Size != 0 && desc.Size != info.Size() {
		return ociv1.Descriptor{}, fmt.Errorf("blob %s size mismatch: descriptor=%d actual=%d", desc.Digest, desc.Size, info.Size())
	}
	desc.Size = info.Size()
	return desc, nil
}

func inferManifestMediaType(data []byte) (string, error) {
	var probe struct {
		MediaType string          `json:"mediaType"`
		Manifests json.RawMessage `json:"manifests"`
		Config    json.RawMessage `json:"config"`
		Layers    json.RawMessage `json:"layers"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return "", err
	}
	if probe.MediaType != "" {
		return probe.MediaType, nil
	}
	if len(probe.Manifests) > 0 {
		return ociv1.MediaTypeImageIndex, nil
	}
	if len(probe.Config) > 0 || len(probe.Layers) > 0 {
		return ociv1.MediaTypeImageManifest, nil
	}
	return "", fmt.Errorf("unsupported json document")
}

func isIndexMediaType(mediaType string) bool {
	return mediaType == ociv1.MediaTypeImageIndex || mediaType == dockerManifestListV2
}

func isManifestMediaType(mediaType string) bool {
	return mediaType == ociv1.MediaTypeImageManifest || mediaType == dockerManifestV2
}
