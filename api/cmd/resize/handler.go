package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cbellee/photo-api/internal/exif"
	"github.com/cbellee/photo-api/internal/models"
	"github.com/cbellee/photo-api/internal/rawimage"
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
	store     storage.BlobStore
	cfg       *Config
	decodeRAW rawDecodeFunc
	rawSlot   chan struct{}
}

// NewHandler creates a new resize Handler.
func NewHandler(store storage.BlobStore, cfg *Config) *Handler {
	return &Handler{store: store, cfg: cfg, decodeRAW: decodeRAW, rawSlot: make(chan struct{}, 1)}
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

	isRAW := rawimage.ContentType(ref.path) != ""
	if isRAW {
		select {
		case h.rawSlot <- struct{}{}:
			defer func() { <-h.rawSlot }()
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for RAW processing slot: %w", ctx.Err())
		}
		if int64(evt.Data.ContentLength) > rawimage.MaxFileSize {
			return nil, fmt.Errorf("RAW event exceeds upload size limit")
		}
	}

	// Download the source blob.
	blobBytes, err := h.store.GetBlob(ctx, ref.path, ref.container)
	if err != nil {
		return nil, fmt.Errorf("downloading blob %s: %w", ref.path, err)
	}
	if isRAW && int64(len(blobBytes)) > rawimage.MaxFileSize {
		return nil, fmt.Errorf("RAW blob %s exceeds upload size limit", ref.path)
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
	metadata = maps.Clone(metadata)
	if metadata == nil {
		metadata = make(map[string]string)
	}

	// Resize the image.
	outputPath := ref.path
	var imgBytes []byte
	if isRAW {
		if err := rawimage.ValidateHeader(ref.path, blobBytes, int64(len(blobBytes))); err != nil {
			return nil, fmt.Errorf("validating RAW %s: %w", ref.path, err)
		}
		start := time.Now()
		src, decodeErr := h.decodeRAW(ctx, blobBytes, ref.path)
		if decodeErr != nil {
			return nil, fmt.Errorf("decoding RAW %s: %w", ref.path, decodeErr)
		}
		imgBytes, err = encodeRAWJPEG(src, h.cfg.MaxImageHeight, h.cfg.MaxImageWidth)
		slog.InfoContext(ctx, "RAW conversion completed", "path", ref.path, "elapsed_ms", time.Since(start).Milliseconds(), "success", err == nil)
		outputPath += ".jpg"
		contentType = "image/jpeg"
		tags = maps.Clone(tags)
		if tags == nil {
			tags = make(map[string]string)
		}
		tags["name"] = utils.StripInvalidTagCharacters(outputPath)
		tags["orientation"] = "0"
		metadata["sourceblob"] = ref.path
		metadata["sourcecontainer"] = ref.container
		metadata["sourcecontenttype"] = rawimage.ContentType(ref.path)
		exifJSON, exifErr := exif.GetExifJSON(bytes.NewReader(blobBytes))
		if exifErr != nil {
			slog.WarnContext(ctx, "RAW EXIF extraction unavailable", "path", ref.path, "error", exifErr)
		} else {
			setImageMetadata(metadata, "ExifData", exifJSON)
		}
	} else {
		imgBytes, err = utils.ResizeImage(blobBytes, contentType, ref.path, h.cfg.MaxImageHeight, h.cfg.MaxImageWidth)
	}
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
	setImageMetadata(metadata, "ContentType", contentType)
	setImageMetadata(metadata, "Size", strconv.Itoa(len(imgBytes)))
	setImageMetadata(metadata, "Height", fmt.Sprint(imgCfg.Height))
	setImageMetadata(metadata, "Width", fmt.Sprint(imgCfg.Width))

	// Save the resized image to the images container.
	err = h.store.SaveBlob(ctx, bytes.NewReader(imgBytes), int64(len(imgBytes)), outputPath, h.cfg.ImagesContainerName, tags, metadata, contentType)
	if err != nil {
		return nil, fmt.Errorf("saving resized blob %s: %w", ref.path, err)
	}

	return nil, nil
}

func setImageMetadata(metadata map[string]string, key, value string) {
	for existing := range metadata {
		if strings.EqualFold(existing, key) {
			delete(metadata, existing)
		}
	}
	metadata[key] = value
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
