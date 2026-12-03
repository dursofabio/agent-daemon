package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

var testDigest = strings.Repeat("ab", 32)

func TestFetchSkill(t *testing.T) {
	blob := bytes.Repeat([]byte("skill-bundle"), 1000)
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(blob)
	})
	// A short total timeout on the base client must not apply to downloads.
	c := newTestClient(t, srv.URL, func(o *Options) { o.HTTPClient = &http.Client{Timeout: time.Nanosecond} })
	rc, err := c.FetchSkill(context.Background(), testDigest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("body %d bytes, %v", len(got), err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	_ = rc.Close() // idempotent
	q := srv.Requests()[0]
	if q.Method != http.MethodGet || q.Path != arp.PathSkill(testDigest) {
		t.Errorf("request %s %s", q.Method, q.Path)
	}
	if q.Header.Get("Authorization") != "Bearer "+testToken || q.Header.Get(arp.HeaderClient) != testClient ||
		q.Header.Get(arp.HeaderCapabilities) == "" || q.Header.Get("Accept-Encoding") != "identity" {
		t.Errorf("headers %v", q.Header)
	}
}

func TestFetchSkillRejectsBadDigest(t *testing.T) {
	c := newTestClient(t, "https://arp.example.test", nil)
	for _, d := range []string{"", "../x", strings.Repeat("A", 64), strings.Repeat("a", 63)} {
		if _, err := c.FetchSkill(context.Background(), d); err == nil || errors.Is(err, ErrTransient) {
			t.Errorf("digest %q: %v", d, err)
		}
	}
}

// transientLike is the check a caller outside the package can make without
// importing it.
func transientLike(err error) bool {
	var t interface{ Transient() bool }
	return errors.As(err, &t) && t.Transient()
}

func TestFetchSkillErrorClassification(t *testing.T) {
	cases := []struct {
		name      string
		h         http.HandlerFunc
		transient bool
	}{
		{"503", func(w http.ResponseWriter, r *http.Request) { writeProblem(w, 503, "") }, true},
		{"502 html", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }, true},
		{"408", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(408) }, true},
		{"429", func(w http.ResponseWriter, r *http.Request) { writeProblem(w, 429, arp.CodeRateLimited) }, true},
		{"bare 404", func(w http.ResponseWriter, r *http.Request) { bare404(w) }, true},
		{"404 not_found", func(w http.ResponseWriter, r *http.Request) { writeProblem(w, 404, arp.CodeNotFound) }, false},
		{"403", func(w http.ResponseWriter, r *http.Request) { writeProblem(w, 403, arp.CodeForbidden) }, false},
		{"401 token_invalid", func(w http.ResponseWriter, r *http.Request) { writeProblem(w, 401, arp.CodeTokenInvalid) }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRecorder(t, tc.h)
			c := newTestClient(t, srv.URL, nil)
			rc, err := c.FetchSkill(context.Background(), testDigest)
			if rc != nil || err == nil {
				t.Fatalf("got body, err %v", err)
			}
			if errors.Is(err, ErrTransient) != tc.transient || transientLike(err) != tc.transient {
				t.Errorf("transient=%v, want %v (%v)", errors.Is(err, ErrTransient), tc.transient, err)
			}
		})
	}
}

func TestFetchSkillNetworkErrorIsTransient(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	c := newTestClient(t, "http://"+addr, nil)
	_, err = c.FetchSkill(context.Background(), testDigest)
	var op *net.OpError
	if !errors.Is(err, ErrTransient) || !errors.As(err, &op) {
		t.Fatalf("got %v", err)
	}
}

// The idle watchdog bounds the wait for headers and every pause in the
// body; its error is transient and a timeout (net.Error).
func TestFetchSkillIdleTimeouts(t *testing.T) {
	t.Run("headers", func(t *testing.T) {
		release := make(chan struct{})
		srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		defer close(release)
		c := newTestClient(t, srv.URL, func(o *Options) { o.DownloadIdleTimeout = 50 * time.Millisecond })
		_, err := c.FetchSkill(context.Background(), testDigest)
		assertIdleTimeout(t, err)
	})
	t.Run("body", func(t *testing.T) {
		release := make(chan struct{})
		srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		defer close(release)
		c := newTestClient(t, srv.URL, func(o *Options) { o.DownloadIdleTimeout = 50 * time.Millisecond })
		rc, err := c.FetchSkill(context.Background(), testDigest)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if string(b) != "partial" {
			t.Errorf("read %q", b)
		}
		assertIdleTimeout(t, err)
	})
	t.Run("slow but steady is fine", func(t *testing.T) {
		srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			for i := 0; i < 6; i++ {
				_, _ = w.Write([]byte("x"))
				w.(http.Flusher).Flush()
				time.Sleep(10 * time.Millisecond)
			}
		})
		c := newTestClient(t, srv.URL, func(o *Options) { o.DownloadIdleTimeout = 300 * time.Millisecond })
		rc, err := c.FetchSkill(context.Background(), testDigest)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		if b, err := io.ReadAll(rc); err != nil || string(b) != "xxxxxx" {
			t.Fatalf("read %q %v", b, err)
		}
	})
}

func assertIdleTimeout(t *testing.T, err error) {
	t.Helper()
	var ne net.Error
	if !errors.Is(err, ErrTransient) || !transientLike(err) || !errors.Is(err, os.ErrDeadlineExceeded) ||
		!errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("want a transient idle timeout, got %v", err)
	}
}

// The caller's own cancellation is never transient.
func TestFetchSkillCallerCancel(t *testing.T) {
	release := make(chan struct{})
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	c := newTestClient(t, srv.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	rc, err := c.FetchSkill(ctx, testDigest)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	time.AfterFunc(20*time.Millisecond, cancel)
	_, err = io.ReadAll(rc)
	if err == nil || errors.Is(err, ErrTransient) || transientLike(err) || KindOf(err) != KindCanceled {
		t.Fatalf("got %v (%v)", err, KindOf(err))
	}
}
