package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	photohandler "github.com/cbellee/photo-api/internal/handler"
	"github.com/cbellee/photo-api/internal/models"
	"github.com/cbellee/photo-api/internal/rawimage"
	"github.com/cbellee/photo-api/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestRAWPipelineSamples(t *testing.T) {
	sampleDir := os.Getenv("RAW_TEST_IMAGE_DIR")
	if sampleDir == "" {
		t.Skip("set RAW_TEST_IMAGE_DIR to enable native LibRaw sample tests")
	}
	samples, err := os.ReadDir(sampleDir)
	require.NoError(t, err)
	expected := map[string]image.Point{
		"IMG_2327.CR2": {X: 799, Y: 1200},
		"IMG_2354.CR2": {X: 1600, Y: 1065},
		"P1020564.RW2": {X: 1596, Y: 1200},
		"P1020567.RW2": {X: 902, Y: 1200},
	}
	formats := make(map[string]bool)
	for _, sample := range samples {
		rawType := rawimage.ContentType(sample.Name())
		if sample.IsDir() || rawType == "" {
			continue
		}
		formats[rawType] = true
		t.Run(sample.Name(), func(t *testing.T) {
			tempDir := t.TempDir()
			t.Setenv("TMPDIR", tempDir)
			sourcePath := filepath.Join(sampleDir, sample.Name())
			original, err := os.ReadFile(sourcePath)
			require.NoError(t, err)
			beforeHash := sha256.Sum256(original)
			body := new(bytes.Buffer)
			writer := multipart.NewWriter(body)
			md, err := json.Marshal(models.ImageTags{
				Collection: "raw-test", Album: "samples", Type: "",
				AlbumImage: true, CollectionImage: true,
			})
			require.NoError(t, err)
			require.NoError(t, writer.WriteField("metadata", string(md)))
			part, err := writer.CreateFormFile("photo", sample.Name())
			require.NoError(t, err)
			_, err = part.Write(original)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			store := &storage.MockBlobStore{}
			cfg := &photohandler.Config{UploadsContainerName: "uploads", MemoryLimitMb: 1}
			req := httptest.NewRequest(http.MethodPost, "/api/upload", body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			response := httptest.NewRecorder()
			photohandler.UploadHandler(store, cfg).ServeHTTP(response, req)
			require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
			require.Len(t, store.SaveBlobCalls, 1)
			uploaded := store.SaveBlobCalls[0]
			require.Equal(t, beforeHash, sha256.Sum256(uploaded.Data))
			require.Equal(t, rawType, uploaded.ContentType)
			store.GetBlobFunc = func(context.Context, string, string) ([]byte, error) {
				return uploaded.Data, nil
			}
			store.GetBlobTagsFunc = func(context.Context, string, string) (map[string]string, error) {
				return uploaded.Tags, nil
			}
			store.GetBlobMetadataFunc = func(context.Context, string, string) (map[string]string, error) {
				return uploaded.Metadata, nil
			}
			workerCfg := testConfig()
			h := NewHandler(store, workerCfg)
			start := time.Now()
			// Emulator events can omit MIME; the original path and bytes must suffice.
			_, err = h.Resize(context.Background(), createTestBindingEvent(
				"https://storage/uploads/"+uploaded.BlobName, "", int32(len(uploaded.Data))))
			require.NoError(t, err)
			require.Less(t, time.Since(start), 15*time.Second, "sample budget on a single CPU")
			require.Len(t, store.SaveBlobCalls, 2, "RAW failure is ACKed, so verify a derivative was actually saved")
			output := store.SaveBlobCalls[1]
			require.Equal(t, uploaded.BlobName+".jpg", output.BlobName)
			require.Equal(t, "image/jpeg", output.ContentType)
			require.Equal(t, workerCfg.ImagesContainerName, output.ContainerName)
			require.Equal(t, output.BlobName, output.Tags["name"])
			require.Equal(t, "true", output.Tags["albumImage"])
			require.Equal(t, "true", output.Tags["collectionImage"])
			img, err := jpeg.Decode(bytes.NewReader(output.Data))
			require.NoError(t, err)
			size := img.Bounds().Size()
			require.LessOrEqual(t, size.X, workerCfg.MaxImageWidth)
			require.LessOrEqual(t, size.Y, workerCfg.MaxImageHeight)
			if want, ok := expected[sample.Name()]; ok {
				require.Equal(t, want, size, "camera rotation must be applied exactly once")
			}
			require.Equal(t, strconv.Itoa(size.X), output.Metadata["Width"])
			require.Equal(t, strconv.Itoa(size.Y), output.Metadata["Height"])
			require.Equal(t, strconv.Itoa(len(output.Data)), output.Metadata["Size"])
			require.Equal(t, "image/jpeg", output.Metadata["ContentType"])
			metadataBytes := 0
			for key, value := range output.Metadata {
				metadataBytes += len(key) + len(value)
			}
			require.LessOrEqual(t, metadataBytes, 8192, "Azure blob metadata limit")
			require.Equal(t, "0", output.Tags["orientation"])
			after, err := os.ReadFile(sourcePath)
			require.NoError(t, err)
			require.Equal(t, beforeHash, sha256.Sum256(after))
			remaining, err := os.ReadDir(tempDir)
			require.NoError(t, err)
			require.Empty(t, remaining)
			if outDir := os.Getenv("RAW_TEST_OUTPUT_DIR"); outDir != "" {
				require.NoError(t, os.MkdirAll(outDir, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(outDir, sample.Name()+".jpg"), output.Data, 0644))
			}
			t.Logf("%s -> %dx%d JPEG, %d bytes, metadata=%d bytes, elapsed=%s", sample.Name(), size.X, size.Y, len(output.Data), metadataBytes, time.Since(start))
		})
	}
	require.True(t, formats["image/x-canon-cr2"], "supply at least one CR2 sample")
	require.True(t, formats["image/x-panasonic-rw2"], "supply at least one RW2 sample")
}
