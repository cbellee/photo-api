package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cbellee/photo-api/internal/storage"
	"github.com/stretchr/testify/require"
)

func testCR2() []byte {
	data := make([]byte, 64)
	copy(data, []byte{'I', 'I', 42, 0, 16, 0, 0, 0, 'C', 'R', 2, 0})
	return data
}

func TestResizeRAW(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "JPEG derivative", true: "decode failure"}[fails], func(t *testing.T) {
			data := testCR2()
			originalTags := map[string]string{"name": "c/a/photo.CR2", "albumImage": "true", "collectionImage": "true"}
			originalMetadata := map[string]string{"width": "100", "WIDTH": "200", "contenttype": "image/x-canon-cr2"}
			store := &storage.MockBlobStore{
				GetBlobFunc: func(context.Context, string, string) ([]byte, error) {
					return data, nil
				},
				GetBlobTagsFunc: func(context.Context, string, string) (map[string]string, error) {
					return originalTags, nil
				},
				GetBlobMetadataFunc: func(context.Context, string, string) (map[string]string, error) {
					return originalMetadata, nil
				},
			}
			h := NewHandler(store, testConfig())
			h.cfg.MaxImageWidth, h.cfg.MaxImageHeight = 100, 50
			h.decodeRAW = func(_ context.Context, got []byte, name string) (image.Image, error) {
				require.Equal(t, data, got)
				require.Equal(t, "c/a/photo.CR2", name)
				if fails {
					return nil, errors.New("corrupt sensor data")
				}
				return image.NewRGBA(image.Rect(0, 0, 400, 300)), nil
			}
			_, err := h.Resize(context.Background(), createTestBindingEvent("https://storage/uploads/c/a/photo.CR2", "", int32(len(data))))
			require.NoError(t, err, "existing binding contract ACKs even permanent errors")
			require.Equal(t, "c/a/photo.CR2", originalTags["name"])
			require.Equal(t, "100", originalMetadata["width"], "do not mutate source maps")
			require.Empty(t, h.rawSlot)
			if fails {
				require.Empty(t, store.SaveBlobCalls)
				return
			}
			require.Len(t, store.SaveBlobCalls, 1)
			output := store.SaveBlobCalls[0]
			require.Equal(t, "c/a/photo.CR2.jpg", output.BlobName)
			require.Equal(t, "test-images", output.ContainerName)
			require.Equal(t, "image/jpeg", output.ContentType)
			require.Equal(t, output.BlobName, output.Tags["name"])
			require.Equal(t, "true", output.Tags["albumImage"])
			require.Equal(t, "true", output.Tags["collectionImage"])
			require.Equal(t, "0", output.Tags["orientation"])
			require.Equal(t, "c/a/photo.CR2", output.Metadata["sourceblob"])
			require.Equal(t, "uploads", output.Metadata["sourcecontainer"])
			require.NotContains(t, output.Metadata, "width")
			require.NotContains(t, output.Metadata, "WIDTH")
			require.Equal(t, "66", output.Metadata["Width"])
			require.Equal(t, "50", output.Metadata["Height"])
			require.Equal(t, "image/jpeg", output.Metadata["ContentType"])
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(output.Data))
			require.NoError(t, err)
			require.Equal(t, 66, cfg.Width)
			require.Equal(t, 50, cfg.Height)
		})
	}
}

func TestResizeRAW_SerializesDownloadsAndCancelsWaitingJob(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	store := &storage.MockBlobStore{
		GetBlobFunc: func(context.Context, string, string) ([]byte, error) {
			return testCR2(), nil
		},
		GetBlobTagsFunc: func(context.Context, string, string) (map[string]string, error) {
			return nil, nil
		},
		GetBlobMetadataFunc: func(context.Context, string, string) (map[string]string, error) {
			return nil, nil
		},
	}
	h := NewHandler(store, testConfig())
	h.decodeRAW = func(context.Context, []byte, string) (image.Image, error) {
		close(started)
		<-release
		return image.NewRGBA(image.Rect(0, 0, 10, 10)), nil
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := h.Resize(context.Background(), createTestBindingEvent("https://storage/uploads/c/a/first.CR2", "", 64))
		firstDone <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.Resize(ctx, createTestBindingEvent("https://storage/uploads/c/a/second.CR2", "", 64))
	require.NoError(t, err, "ACK contract also applies to a cancelled waiter")
	close(release)
	require.NoError(t, <-firstDone)
	require.Len(t, store.GetBlobCalls, 1, "a waiting job must not download another RAW into memory")
	require.Len(t, store.SaveBlobCalls, 1)
}

func TestResizeRAW_RejectsOversizedEventBeforeDownload(t *testing.T) {
	store := &storage.MockBlobStore{}
	h := NewHandler(store, testConfig())
	_, err := h.Resize(context.Background(), createTestBindingEvent("https://storage/uploads/c/a/large.RW2", "", 129<<20))
	require.NoError(t, err)
	require.Empty(t, store.GetBlobCalls)
	require.Empty(t, store.SaveBlobCalls)
}

func TestEncodeRAWJPEG_Bounds(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		width, height         int
		maxWidth, maxHeight   int
		wantWidth, wantHeight int
	}{
		{"both bounds", 400, 300, 100, 50, 66, 50},
		{"portrait", 300, 400, 100, 50, 37, 50},
		{"no upscale", 20, 10, 100, 50, 20, 10},
		{"narrow", 1, 200, 100, 50, 1, 50},
		{"avoid double rounding", 4608, 3464, 1600, 1200, 1596, 1200},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := encodeRAWJPEG(image.NewRGBA(image.Rect(0, 0, tt.width, tt.height)), tt.maxHeight, tt.maxWidth)
			require.NoError(t, err)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(output))
			require.NoError(t, err)
			require.Equal(t, tt.wantWidth, cfg.Width)
			require.Equal(t, tt.wantHeight, cfg.Height)
		})
	}
	_, err := encodeRAWJPEG(image.NewRGBA(image.Rect(0, 0, 10, 10)), 0, 100)
	require.Error(t, err)
}

func TestRAWDimensionPreflight(t *testing.T) {
	for _, info := range []string{"", "file\tdecoder()\tF=0x0 RS=0x1", "file\tdecoder()\tF=0x0 RS=10000x10000", "file RS=NaNx2"} {
		require.Error(t, validateRAWInfo([]byte(info)))
	}
	require.NoError(t, validateRAWInfo([]byte("input.CR2\tlossless_jpeg_load_raw()\tF=158x52x0x0 RS=5360x3516\tCanon/EOS 7D\n")))
}

func TestDecodeRAW_InvalidAndCancelled(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	_, err := decodeRAW(context.Background(), []byte("bad"), "photo.CR2")
	require.Error(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = decodeRAW(ctx, testCR2(), "photo.CR2")
	require.ErrorIs(t, err, context.Canceled)
	remaining, err := os.ReadDir(tempDir)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestRAWCommand_TimeoutAndOutputLimit(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("PHOTO_RAW_COMMAND_HELPER", "timeout")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = runRAWCommand(ctx, executable, "-test.run=^TestRAWCommandHelper$")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second, "decoder must actually be terminated: %v", err)
	t.Setenv("PHOTO_RAW_COMMAND_HELPER", "output")
	_, err = runRAWCommand(context.Background(), executable, "-test.run=^TestRAWCommandHelper$")
	require.ErrorContains(t, err, "exceeds 16 KiB")
}

func TestRAWCommandHelper(t *testing.T) {
	switch os.Getenv("PHOTO_RAW_COMMAND_HELPER") {
	case "timeout":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	case "output":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), 32<<10))
		os.Exit(0)
	}
}

func TestDecodeRAW_CorruptNative(t *testing.T) {
	if _, err := exec.LookPath("raw-identify"); err != nil {
		t.Skip("install libraw-bin to enable corrupt-file native test")
	}
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	_, err := decodeRAW(context.Background(), testCR2(), "corrupt.CR2")
	require.Error(t, err)
	remaining, err := filepath.Glob(filepath.Join(tempDir, "photo-raw-*"))
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestDecodeRAW_PreflightRejectsOversize(t *testing.T) {
	binDir := t.TempDir()
	tempDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("TMPDIR", tempDir)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "raw-identify"),
		[]byte("#!/bin/sh\nprintf 'input\\tdecoder()\\tF=0 RS=10000x10000\\tCamera\\n'\n"), 0700))
	_, err := decodeRAW(context.Background(), testCR2(), "large.CR2")
	require.ErrorContains(t, err, "oversized RAW sensor dimensions")
	remaining, err := os.ReadDir(tempDir)
	require.NoError(t, err)
	require.Empty(t, remaining, "reject before invoking dcraw_emu and clean up")
}
