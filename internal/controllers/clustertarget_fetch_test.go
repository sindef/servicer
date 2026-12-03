package controllers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchURLBytesReturnsBeforeContextDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a hung operator manifest host that never answers.
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	started := time.Now()
	if _, err := fetchURLBytes(ctx, server.URL); err == nil {
		t.Fatal("fetchURLBytes returned nil error for a blocked server")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("fetchURLBytes blocked for %v, well past the context deadline", elapsed)
	}
}

func TestFetchURLBytesRejectsOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		padding := bytes.Repeat([]byte("x"), 1<<20)
		var written int64
		for written <= maxFetchedURLBytes {
			n, err := w.Write(padding)
			if err != nil {
				return
			}
			written += int64(n)
		}
	}))
	defer server.Close()

	body, err := fetchURLBytes(context.Background(), server.URL)
	if err == nil {
		t.Fatalf("fetchURLBytes accepted an oversized body (%d bytes)", len(body))
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("fetchURLBytes returned unexpected error: %v", err)
	}
}

func TestFetchURLBytesRejectsNonOKStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := fetchURLBytes(context.Background(), server.URL)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("fetchURLBytes returned %v, want HTTP 500 error", err)
	}
}

func TestFetchURLBytesReturnsBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "apiVersion: v1\nkind: Namespace\n")
	}))
	defer server.Close()

	body, err := fetchURLBytes(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("fetchURLBytes: %v", err)
	}
	if string(body) != "apiVersion: v1\nkind: Namespace\n" {
		t.Fatalf("fetchURLBytes returned unexpected body %q", body)
	}
}
