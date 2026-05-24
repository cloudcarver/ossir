package registry

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"

	digest "github.com/opencontainers/go-digest"

	"github.com/cloudcarver/ossir/internal/oci"
	"github.com/cloudcarver/ossir/internal/store"
)

type Handler struct {
	service         *oci.Service
	internalService *oci.Service
}

func NewHandler(service *oci.Service) *Handler {
	return &Handler{service: service}
}

func NewHandlerWithInternal(service, internalService *oci.Service) *Handler {
	return &Handler{service: service, internalService: internalService}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")

	service := h.service
	path := r.URL.Path
	if h.internalService != nil && isInternalHost(r.Host) {
		service = h.internalService
	}

	switch path {
	case "/v2", "/v2/":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.writeError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed", r.Method)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	if !strings.HasPrefix(path, "/v2/") {
		http.NotFound(w, r)
		return
	}

	resource := strings.TrimPrefix(path, "/v2/")
	if name, reference, ok := splitResource(resource, "/manifests/"); ok {
		h.handleManifest(w, r, service, name, reference)
		return
	}
	if name, reference, ok := splitResource(resource, "/blobs/"); ok {
		h.handleBlob(w, r, service, name, reference)
		return
	}

	h.writeError(w, http.StatusNotFound, "UNSUPPORTED", "unsupported registry route", path)
}

func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request, service *oci.Service, repository, reference string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed", r.Method)
		return
	}

	data, descriptor, err := service.ReadManifest(r.Context(), repository, reference)
	if err != nil {
		if store.IsNotFound(err) {
			h.writeError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown", reference)
			return
		}
		h.writeOCIError(w, err)
		return
	}

	w.Header().Set("Content-Type", descriptor.MediaType)
	w.Header().Set("Docker-Content-Digest", descriptor.Digest.String())
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (h *Handler) handleBlob(w http.ResponseWriter, r *http.Request, service *oci.Service, repository, reference string) {
	if err := oci.ValidateRepository(repository); err != nil {
		h.writeError(w, http.StatusBadRequest, "NAME_INVALID", "invalid repository name", repository)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed", r.Method)
		return
	}

	dgst := digest.Digest(reference)
	if err := dgst.Validate(); err != nil {
		h.writeError(w, http.StatusBadRequest, "DIGEST_INVALID", "invalid digest", reference)
		return
	}

	if r.Method == http.MethodHead {
		info, err := service.HeadBlob(r.Context(), dgst)
		if err != nil {
			if store.IsNotFound(err) {
				h.writeError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry", reference)
				return
			}
			h.writeOCIError(w, err)
			return
		}
		if info.ContentType != "" {
			w.Header().Set("Content-Type", info.ContentType)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
		w.Header().Set("Docker-Content-Digest", dgst.String())
		w.WriteHeader(http.StatusOK)
		return
	}

	location, err := service.BlobRedirectURL(r.Context(), dgst)
	if err != nil {
		if store.IsNotFound(err) {
			h.writeError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry", reference)
			return
		}
		h.writeOCIError(w, err)
		return
	}

	w.Header().Set("Docker-Content-Digest", dgst.String())
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func (h *Handler) writeOCIError(w http.ResponseWriter, err error) {
	switch {
	case store.IsNotFound(err):
		h.writeError(w, http.StatusNotFound, "BLOB_UNKNOWN", "object not found", err.Error())
	default:
		h.writeError(w, http.StatusInternalServerError, "UNKNOWN", "internal error", err.Error())
	}
}

func (h *Handler) writeError(w http.ResponseWriter, status int, code, message string, detail any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"errors": []map[string]any{
			{
				"code":    code,
				"message": message,
				"detail":  detail,
			},
		},
	})
}

func splitResource(resource, needle string) (string, string, bool) {
	index := strings.LastIndex(resource, needle)
	if index <= 0 {
		return "", "", false
	}
	name := resource[:index]
	reference := resource[index+len(needle):]
	if name == "" || reference == "" {
		return "", "", false
	}
	return name, reference, true
}

func isInternalHost(host string) bool {
	hostname := host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		hostname = parsedHost
	}
	hostname = strings.TrimSuffix(strings.ToLower(hostname), ".")
	return strings.HasPrefix(hostname, "internal.")
}

func HandleFCHTTP(handler http.Handler) func(context.Context, http.ResponseWriter, *http.Request) error {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
		handler.ServeHTTP(w, r.WithContext(ctx))
		return nil
	}
}
