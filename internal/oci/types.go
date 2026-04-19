package oci

import (
	"time"

	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
)

type TagCurrent struct {
	SchemaVersion int       `json:"schemaVersion"`
	Revision      string    `json:"revision"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type TagRevision struct {
	SchemaVersion int              `json:"schemaVersion"`
	Repository    string           `json:"repository"`
	Tag           string           `json:"tag"`
	Revision      string           `json:"revision"`
	CreatedAt     time.Time        `json:"createdAt"`
	PublishedBy   string           `json:"publishedBy,omitempty"`
	Target        ociv1.Descriptor `json:"target"`
}

type TagsIndex struct {
	SchemaVersion int       `json:"schemaVersion"`
	Tags          []string  `json:"tags"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type PublishParams struct {
	LayoutPath   string
	Repository   string
	Tag          string
	SourceRef    string
	SourceDigest string
	PublishedBy  string
}

type PublishResult struct {
	Repository    string
	Tag           string
	Revision      string
	Target        ociv1.Descriptor
	UploadedBlobs int
	SkippedBlobs  int
	Warning       string
}

type DeleteTagResult struct {
	Repository string
	Tag        string
	Deleted    bool
	Warning    string
}

type DeleteRepositoryResult struct {
	Repository  string
	DeletedTags int
	Warning     string
}

type RebuildTagsIndexResult struct {
	Repository string
	Tags       []string
}
