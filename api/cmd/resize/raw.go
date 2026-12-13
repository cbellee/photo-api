package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cbellee/photo-api/internal/rawimage"
	"golang.org/x/image/draw"
	"golang.org/x/image/tiff"
)

const maxRAWPixels = 40_000_000
const rawTimeout = 60 * time.Second

type rawDecodeFunc func(context.Context, []byte, string) (image.Image, error)

func decodeRAW(ctx context.Context, data []byte, name string) (image.Image, error) {
	if int64(len(data)) > rawimage.MaxFileSize {
		return nil, fmt.Errorf("RAW exceeds %d byte limit", rawimage.MaxFileSize)
	}
	if err := rawimage.ValidateHeader(name, data, int64(len(data))); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, rawTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "photo-raw-")
	if err != nil {
		return nil, fmt.Errorf("creating RAW temporary directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.ErrorContext(ctx, "removing RAW temporary directory", "error", err)
		}
	}()
	input := filepath.Join(dir, "input"+strings.ToLower(filepath.Ext(name)))
	output := filepath.Join(dir, "output.tiff")
	if err := os.WriteFile(input, data, 0600); err != nil {
		return nil, fmt.Errorf("writing RAW temporary file: %w", err)
	}

	// Identify before unpacking sensor data so oversized images never enter demosaicing.
	info, err := runRAWCommand(ctx, "raw-identify", "-u", "-f", input)
	if err != nil {
		return nil, fmt.Errorf("identifying RAW: %w", err)
	}
	if err := validateRAWInfo(info); err != nil {
		return nil, err
	}
	// LibRaw applies camera orientation here. Do not rotate the resulting pixels again.
	if _, err := runRAWCommand(ctx, "dcraw_emu", "-T", "-w", "-o", "1", "-q", "3", "-Z", output, input); err != nil {
		return nil, fmt.Errorf("developing RAW: %w", err)
	}
	file, err := os.Open(output)
	if err != nil {
		return nil, fmt.Errorf("opening developed TIFF: %w", err)
	}
	defer file.Close()
	cfg, err := tiff.DecodeConfig(file)
	if err != nil {
		return nil, fmt.Errorf("reading developed TIFF dimensions: %w", err)
	}
	if !validRAWDimensions(cfg.Width, cfg.Height) {
		return nil, fmt.Errorf("developed TIFF exceeds pixel limit")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewinding developed TIFF: %w", err)
	}
	img, err := tiff.Decode(file)
	if err != nil {
		return nil, fmt.Errorf("decoding developed TIFF: %w", err)
	}
	return img, nil
}

func validRAWDimensions(width, height int) bool {
	return width > 0 && height > 0 && width <= maxRAWPixels/height
}

func validateRAWInfo(info []byte) error {
	for _, field := range strings.Fields(string(info)) {
		if !strings.HasPrefix(field, "RS=") {
			continue
		}
		dimensions := strings.Split(strings.TrimPrefix(field, "RS="), "x")
		if len(dimensions) == 2 {
			width, widthErr := strconv.Atoi(dimensions[0])
			height, heightErr := strconv.Atoi(dimensions[1])
			if widthErr == nil && heightErr == nil && validRAWDimensions(width, height) {
				return nil
			}
		}
		return fmt.Errorf("invalid or oversized RAW sensor dimensions %q", field)
	}
	return fmt.Errorf("raw-identify did not report sensor dimensions")
}

type commandOutput struct {
	buffer bytes.Buffer
}

func (b *commandOutput) Write(p []byte) (int, error) {
	if b.buffer.Len()+len(p) > 16<<10 {
		return 0, fmt.Errorf("RAW command output exceeds 16 KiB")
	}
	return b.buffer.Write(p)
}

func runRAWCommand(ctx context.Context, binary string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "OMP_NUM_THREADS=1", "LC_ALL=C")
	var stdout, stderr commandOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", binary, errors.Join(ctx.Err(), err))
		}
		return nil, fmt.Errorf("%s: %w: %s", binary, err, strings.TrimSpace(stderr.buffer.String()))
	}
	return stdout.buffer.Bytes(), nil
}

func encodeRAWJPEG(src image.Image, maxHeight, maxWidth int) ([]byte, error) {
	width, height := src.Bounds().Dx(), src.Bounds().Dy()
	if maxWidth <= 0 || maxHeight <= 0 || !validRAWDimensions(width, height) {
		return nil, fmt.Errorf("invalid RAW resize dimensions")
	}
	maxWidth, maxHeight = min(maxWidth, width), min(maxHeight, height)
	if int64(width)*int64(maxHeight) > int64(height)*int64(maxWidth) {
		height = max(1, int(int64(height)*int64(maxWidth)/int64(width)))
		width = maxWidth
	} else {
		width = max(1, int(int64(width)*int64(maxHeight)/int64(height)))
		height = maxHeight
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var output bytes.Buffer
	if err := jpeg.Encode(&output, dst, &jpeg.Options{Quality: 90}); err != nil {
		return nil, fmt.Errorf("encoding RAW JPEG: %w", err)
	}
	return output.Bytes(), nil
}
