package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cbellee/photo-api/internal/models"
	"github.com/cbellee/photo-api/internal/storage"
	"github.com/cbellee/photo-api/internal/utils"
	"github.com/dapr/go-sdk/service/common"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var tracer = otel.Tracer("resize-api")

// blobRef holds the decomposed parts of a blob URL.
type blobRef struct {
	container  string
	path       string
	collection string
	album      string
}

// Handler processes resize events from the Dapr binding.
type Handler struct {
	store storage.BlobStore
	cfg   *Config
}

// NewHandler creates a new resize Handler.
func NewHandler(store storage.BlobStore, cfg *Config) *Handler {
	return &Handler{store: store, cfg: cfg}
}

// Resize is the Dapr binding invocation handler for image-resize events.
// It always returns nil so Dapr ACKs the message.  Returning a non-nil
// error causes Dapr to NACK the RabbitMQ message, which requeues it and
// creates an infinite retry loop for non-transient failures (e.g. 404).
func (h *Handler) Resize(ctx context.Context, in *common.BindingEvent) (out []byte, err error) {
	ctx, span := tracer.Start(ctx, "resize.Resize")
	defer span.End()
	defer func() {
		if err != nil {
			slog.ErrorContext(ctx, "resize failed (message acknowledged to prevent requeue)", "error", err)
			span.RecordError(err)
			err = nil // ACK — reprocessing will not fix non-transient errors
		}
	}()

	if in == nil {
		return nil, fmt.Errorf("received nil binding event")
	}
	slog.InfoContext(ctx, "resize binding invoked", "binding", h.cfg.UploadsQueueBinding, "data_len", len(in.Data), "metadata", in.Metadata)

	// Parse the incoming event.
	evt, err := utils.ConvertToEvent(in)
	if err != nil {
		return nil, fmt.Errorf("converting binding event: %w", err)
	}
	h.logEvent(ctx, evt, in)

	// Decompose the blob URL.
	ref, err := parseBlobRef(evt.Data.URL)
	if err != nil {
		return nil, fmt.Errorf("parsing blob URL: %w", err)
	}
	span.SetAttributes(
		attribute.String("blob.container", ref.container),
		attribute.String("blob.path", ref.path),
		attribute.String("blob.collection", ref.collection),
		attribute.String("blob.album", ref.album),
	)
	slog.InfoContext(ctx, "processing blob", "container", ref.container, "path", ref.path, "album", ref.album, "collection", ref.collection)

	// Download the source blob.
	blobBytes, err := h.store.GetBlob(ctx, ref.path, ref.container)
	if err != nil {
		return nil, fmt.Errorf("downloading blob %s: %w", ref.path, err)
	}

	// Event payloads may omit ContentType; detect it from the bytes so
	// resize can still proceed for emulator-published events.
	contentType := resolveImageContentType(evt.Data.ContentType, blobBytes)

	// Fetch existing tags and metadata.
	tags, err := h.store.GetBlobTags(ctx, ref.path, ref.container)
	if err != nil {
		return nil, fmt.Errorf("getting blob tags for %s: %w", ref.path, err)
	}
	metadata, err := h.store.GetBlobMetadata(ctx, ref.path, ref.container)
	if err != nil {
		return nil, fmt.Errorf("getting blob metadata for %s: %w", ref.path, err)
	}
	metadata["ContentType"] = contentType

	// Resize the image.
	imgBytes, err := utils.ResizeImage(blobBytes, contentType, ref.path, h.cfg.MaxImageHeight, h.cfg.MaxImageWidth)
	if err != nil {
		return nil, fmt.Errorf("resizing image %s: %w", ref.path, err)
	}

	// Read the dimensions of the resized image.
	imgCfg, _, err := image.DecodeConfig(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, fmt.Errorf("decoding resized image config %s: %w", ref.path, err)
	}
	slog.InfoContext(ctx, "resized image", "path", ref.path, "height", imgCfg.Height, "width", imgCfg.Width, "bytes", len(imgBytes))

	// Enrich metadata with the new dimensions.
	metadata["Size"] = strconv.Itoa(len(imgBytes))
	metadata["Height"] = fmt.Sprint(imgCfg.Height)
	metadata["Width"] = fmt.Sprint(imgCfg.Width)

	// Save the resized image to the images container.
	err = h.store.SaveBlob(ctx, bytes.NewReader(imgBytes), int64(len(imgBytes)), ref.path, h.cfg.ImagesContainerName, tags, metadata, contentType)
	if err != nil {
		return nil, fmt.Errorf("saving resized blob %s: %w", ref.path, err)
	}

	return nil, nil
}

// parseBlobRef decomposes an Azure Blob Storage URL into its constituent parts.
// Expected URL format: https://<account>.<suffix>/<container>/<collection>/<album>/<file>
func parseBlobRef(rawURL string) (blobRef, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return blobRef{}, fmt.Errorf("invalid URL %q: %w", rawURL, err)
	}

	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) < 4 {
		return blobRef{}, fmt.Errorf("URL path %q requires at least 4 segments (container/collection/album/file), got %d", u.Path, len(parts))
	}

	return blobRef{
		container:  parts[0],
		collection: parts[1],
		album:      parts[2],
		path:       strings.Join(parts[1:], "/"),
	}, nil
}

func resolveImageContentType(eventContentType string, blobBytes []byte) string {
	if strings.HasPrefix(eventContentType, "image/") {
		return eventContentType
	}

	detected := http.DetectContentType(blobBytes)
	if strings.HasPrefix(detected, "image/") {
		// Normalize jpeg aliases to what ResizeImage expects.
		if detected == "image/jpg" {
			return "image/jpeg"
		}
		return detected
	}

	// Let ResizeImage return the final unsupported format error.
	return eventContentType
}

// logEvent writes structured debug information about the incoming event.
func (h *Handler) logEvent(ctx context.Context, evt models.Event, in *common.BindingEvent) {
	slog.DebugContext(ctx, "input binding handler",
		"name", h.cfg.UploadsQueueBinding,
		"subject", evt.Subject,
		"topic", evt.Topic,
		"event_time", evt.EventTime,
		"id", evt.ID,
		"api", evt.Data.API,
		"type", evt.EventType,
		"content_length", evt.Data.ContentLength,
		"content_type", evt.Data.ContentType,
		"etag", evt.Data.ETag,
		"metadata", in.Metadata,
		"url", evt.Data.URL,
	)
}
