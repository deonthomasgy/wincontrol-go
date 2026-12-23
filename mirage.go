package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The CLI accepts an encoded image via /dev/stdin. Use the captured bytes so
// a concurrent capture to the same filename cannot change the analysis.
func describeScreenshot(ctx context.Context, image []byte) (json.RawMessage, error) {
	exe, err := exec.LookPath("cactus")
	if err != nil {
		// uv tool install uses ~/.local/bin, often outside systemd's user PATH.
		home, homeErr := os.UserHomeDir()
		if homeErr == nil {
			exe, err = exec.LookPath(filepath.Join(home, ".local", "bin", "cactus"))
		}
		if err != nil {
			return nil, fmt.Errorf("Mirage needs the cactus CLI; install it with 'uv tool install cactus-compute'")
		}
	}
	// Cactus checks the Hub on startup, even for cached weights. Only go
	// online when the pinned artifacts are missing and the caller allows it.
	run := func(offline bool) ([]byte, error) {
		cmd := exec.CommandContext(ctx, exe, "mirage", "describe", "/dev/stdin", "--options", `{"fields":["bbox","score"]}`)
		cmd.Stdin = bytes.NewReader(image)
		cmd.Env = append(os.Environ(), "CACTUS_TELEMETRY=0")
		if offline {
			cmd.Env = append(cmd.Env, "HF_HUB_OFFLINE=1")
		}
		return cmd.Output()
	}
	data, err := run(true)
	var failure *exec.ExitError
	if errors.As(err, &failure) && bytes.Contains(failure.Stderr, []byte("LocalEntryNotFoundError")) && os.Getenv("HF_HUB_OFFLINE") == "" && ctx.Err() == nil {
		data, err = run(false)
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("Mirage analysis: %w", ctx.Err())
	}
	if err != nil {
		if errors.As(err, &failure) {
			return nil, fmt.Errorf("Mirage analysis: %w %s", err, bytes.TrimSpace(failure.Stderr))
		}
		return nil, fmt.Errorf("Mirage analysis: %w", err)
	}
	data = bytes.TrimSpace(data)
	if !json.Valid(data) || len(data) == 0 || data[0] != '{' {
		return nil, fmt.Errorf("Mirage returned an invalid description")
	}
	return json.RawMessage(data), nil
}

func (v *videoFeed) screenshotHandler() http.HandlerFunc {
	// Interactive inference shares the host CPU with capture and streaming.
	active := make(chan struct{}, 1)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-WinControl-Screenshot") != "1" {
			http.Error(w, "Use the viewer to capture a screenshot.", http.StatusBadRequest)
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			http.Error(w, "A screenshot is being analyzed. Try again shortly.", http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), v.timeout)
		defer cancel()
		b := v.bridge
		var image []byte
		var err error
		if v.direct != nil {
			if image, err = v.direct.screenshot(ctx, "jpeg", 0); err != nil {
				http.Error(w, "Windows is not connected.", http.StatusServiceUnavailable)
				return
			}
		} else {
			if err := b.connect(ctx); err != nil {
				http.Error(w, "The RDP window is unavailable.", http.StatusServiceUnavailable)
				return
			}
			if image, err = b.screenshot(ctx, "jpeg"); err != nil {
				http.Error(w, "Could not capture the RDP window.", http.StatusBadGateway)
				return
			}
		}
		result := struct {
			JPEG    []byte          `json:"jpeg"`
			OCRText string          `json:"ocrText,omitempty"`
			Details json.RawMessage `json:"details,omitempty"`
			Error   string          `json:"error,omitempty"`
		}{JPEG: image}
		result.Details, err = describeScreenshot(ctx, image)
		if err != nil {
			log.Printf("screenshot description: %v", err)
			if r.Context().Err() != nil {
				return
			}
			ocr, stop := context.WithTimeout(r.Context(), v.timeout)
			defer stop()
			text, ocrErr := b.ocr(ocr, image, "--psm", "11")
			result.OCRText = strings.TrimSpace(string(text))
			result.Error = "Mirage was unavailable."
			if ocrErr != nil {
				log.Printf("screenshot OCR: %v", ocrErr)
				result.Error += " Text recognition also failed."
			} else if result.OCRText == "" {
				result.Error += " OCR found no readable text."
			}

		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}

// Runs Tesseract on an image, with these options after its input and output.
// Uses the host's Tesseract, or else the bridge container's.
func (b bridge) ocr(ctx context.Context, image []byte, options ...string) ([]byte, error) {
	args := append([]string{"stdin", "stdout"}, options...)
	if path, err := exec.LookPath("tesseract"); err == nil {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Stdin = bytes.NewReader(image)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			if detail := strings.TrimSpace(stderr.String()); detail != "" {
				return nil, fmt.Errorf("tesseract: %w (%s)", err, detail)
			}
			return nil, fmt.Errorf("tesseract: %w", err)
		}
		return out, nil
	}
	out, err := b.run(ctx, image, append([]string{"tesseract"}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("%w (install tesseract-ocr for text recognition without the bridge container)", err)
	}
	return out, nil
}
