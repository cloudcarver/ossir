package oci

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	digest "github.com/opencontainers/go-digest"
)

type Paths struct {
	BlobPrefix string
	RepoPrefix string
}

func DefaultPaths() Paths {
	return Paths{
		BlobPrefix: "oci/blobs",
		RepoPrefix: "oci/repos",
	}
}

func (p Paths) Blob(dgst digest.Digest) string {
	hex := dgst.Encoded()
	prefix := hex
	if len(prefix) > 2 {
		prefix = prefix[:2]
	}
	return path.Join(p.BlobPrefix, dgst.Algorithm().String(), prefix, hex)
}

func (p Paths) ParseBlobKey(key string) (digest.Digest, bool) {
	prefix := strings.TrimRight(p.BlobPrefix, "/") + "/"
	if !strings.HasPrefix(key, prefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(key, prefix), "/")
	if len(parts) != 3 {
		return "", false
	}
	if len(parts[1]) != 2 {
		return "", false
	}
	dgst := digest.NewDigestFromEncoded(digest.Algorithm(parts[0]), parts[2])
	if err := dgst.Validate(); err != nil {
		return "", false
	}
	return dgst, true
}

func (p Paths) TagCurrent(repo, tag string) string {
	return path.Join(p.RepoPrefix, repo, "refs", "tags", escapeTag(tag), "current.json")
}

func (p Paths) TagCurrentPrefix(repo string) string {
	return path.Join(p.RepoPrefix, repo, "refs", "tags")
}

func (p Paths) TagRevision(repo, tag, revision string) string {
	return path.Join(p.RepoPrefix, repo, "refs", "tags", escapeTag(tag), "revisions", revision+".json")
}

func (p Paths) TagsIndex(repo string) string {
	return path.Join(p.RepoPrefix, repo, "meta", "tags-index.json")
}

func (p Paths) ParseTagCurrentKey(key string) (string, string, bool) {
	prefix := strings.TrimRight(p.RepoPrefix, "/") + "/"
	if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, "/current.json") {
		return "", "", false
	}

	trimmed := strings.TrimSuffix(strings.TrimPrefix(key, prefix), "/current.json")
	index := strings.Index(trimmed, "/refs/tags/")
	if index <= 0 {
		return "", "", false
	}

	repo := trimmed[:index]
	tagEscaped := trimmed[index+len("/refs/tags/"):]
	if repo == "" || tagEscaped == "" {
		return "", "", false
	}

	tag, err := url.PathUnescape(tagEscaped)
	if err != nil {
		return "", "", false
	}
	return repo, tag, true
}

func (p Paths) ParseTagRevisionKey(key string) (string, string, string, bool) {
	prefix := strings.TrimRight(p.RepoPrefix, "/") + "/"
	if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, ".json") {
		return "", "", "", false
	}

	trimmed := strings.TrimSuffix(strings.TrimPrefix(key, prefix), ".json")
	index := strings.Index(trimmed, "/refs/tags/")
	if index <= 0 {
		return "", "", "", false
	}

	repo := trimmed[:index]
	rest := trimmed[index+len("/refs/tags/"):]
	parts := strings.Split(rest, "/revisions/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", false
	}

	tag, err := url.PathUnescape(parts[0])
	if err != nil {
		return "", "", "", false
	}
	return repo, tag, parts[1], true
}

func ValidateRepository(repo string) error {
	if repo == "" {
		return fmt.Errorf("repository is required")
	}
	if strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") {
		return fmt.Errorf("repository must not start or end with slash")
	}
	for _, segment := range strings.Split(repo, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("repository contains invalid path segment %q", segment)
		}
	}
	return nil
}

func ValidateTag(tag string) error {
	if tag == "" {
		return fmt.Errorf("tag is required")
	}
	if strings.Contains(tag, "/") {
		return fmt.Errorf("tag must not contain slash")
	}
	if tag == "." || tag == ".." {
		return fmt.Errorf("tag is invalid")
	}
	return nil
}

func escapeTag(tag string) string {
	return url.PathEscape(tag)
}
