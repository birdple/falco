package handlers

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/birdple/falco/internal/config"
)

func TestAdmissionCancellationAndRelease(t *testing.T) {
	h := &Handler{admission: newAdmissionController(nil)}
	release, fe := h.admit(context.Background(), admissionMaxBytes)
	if fe != nil {
		t.Fatal(fe)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *fetchError, 1)
	go func() { _, err := h.admit(ctx, 1); done <- err }()
	deadline := time.After(time.Second)
	for {
		h.admission.mu.Lock()
		waiting := h.admission.waiting
		h.admission.mu.Unlock()
		if waiting == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("request did not queue")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	if err := <-done; err == nil || err.code != "PROCESSING_BUSY" {
		t.Fatalf("unexpected error: %v", err)
	}
	release()
	release()
	h.admission.mu.Lock()
	defer h.admission.mu.Unlock()
	if h.admission.active != 0 || h.admission.bytes != 0 || h.admission.waiting != 0 {
		t.Fatalf("leaked admission: %+v", h.admission)
	}
}

func TestMultipartFileLimit(t *testing.T) {
	const limit = 1024
	for _, size := range []int{limit, limit + 1} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "test.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		payload, fe := readMultipartBody(req, limit)
		if size == limit && (fe != nil || len(payload.data) != limit) {
			t.Fatalf("exact limit: %v", fe)
		}
		if size > limit && (fe == nil || fe.status != 413) {
			t.Fatalf("oversize: %v", fe)
		}
	}
}

func TestAdmissionConfiguration(t *testing.T) {
	cfg := &config.Config{Processing: config.ProcessingConfig{MaxInFlight: 1, MaxQueued: 1, MemoryMB: 12, QueueTimeoutMS: 20, MaxSourceSizeMB: 11}}
	h := &Handler{config: cfg, admission: newAdmissionController(cfg)}
	if h.maxSourceBytes() != 11<<20 {
		t.Fatal("source limit ignored")
	}
	release, fe := h.admit(context.Background(), 12<<20)
	if fe != nil {
		t.Fatal(fe)
	}
	defer release()
	if _, fe := h.admit(context.Background(), 1); fe == nil || fe.code != "PROCESSING_BUSY" {
		t.Fatal("expected timeout")
	}
	if _, fe := h.admit(context.Background(), 13<<20); fe == nil {
		t.Fatal("expected memory limit")
	}
}
