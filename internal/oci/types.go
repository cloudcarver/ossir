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
	LayoutPath        string
	Repository        string
	Tag               string
	SourceRef         string
	SourceDigest      string
	PublishedBy       string
	UploadConcurrency int
	Progress          PublishProgressFunc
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

type PublishProgressFunc func(PublishProgressEvent)

type PublishProgressStatus string

const (
	PublishProgressUploading PublishProgressStatus = "uploading"
	PublishProgressRetrying  PublishProgressStatus = "retrying"
	PublishProgressUploaded  PublishProgressStatus = "uploaded"
	PublishProgressSkipped   PublishProgressStatus = "skipped"
)

type PublishProgressEvent struct {
	Status         PublishProgressStatus
	Descriptor     ociv1.Descriptor
	Index          int
	Total          int
	Completed      int
	Uploaded       int
	Skipped        int
	BytesCompleted int64
	BytesTotal     int64
	RetryAttempt   int
	RetryDelay     time.Duration
	Error          string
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
