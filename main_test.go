package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBloomFilterConcurrent(t *testing.T) {
	bf := NewBloomFilter(10000, 7)
	const workers = 8
	const perWorker = 250

	var added atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				key := []byte(fmt.Sprintf("https://example.com/item/%d", i))
				if !bf.TestAndAdd(key) {
					added.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()

	if added.Load() > perWorker || added.Load() < perWorker-5 {
		t.Fatalf("expected ~%d unique additions, got %d", perWorker, added.Load())
	}
	if !bf.Test([]byte("https://example.com/item/42")) {
		t.Fatal("expected inserted item to test positive")
	}
}

func TestHyperLogLog14Estimate(t *testing.T) {
	hll := NewHyperLogLog14()
	const n = 5000
	for i := 0; i < n; i++ {
		hll.Insert([]byte(fmt.Sprintf("https://example.org/doc/%d", i)))
	}
	est := hll.Estimate()
	diff := float64(est) - float64(n)
	if diff < 0 {
		diff = -diff
	}
	if diff/float64(n) > 0.05 {
		t.Fatalf("HLL estimate %d outside 5%% tolerance of %d", est, n)
	}
}

func TestTwoTierTokenizer(t *testing.T) {
	tc := NewTokenizerCoordinator(1024, 4096)
	base, _ := url.Parse("https://example.com/section/index.html")

	smallHTML := []byte(`<html><body>
		<a data-href="https://evil.example/fake.pdf" href="sub/page.html">Sub</a>
		<a href="/papers/guide.pdf?v=2">PDF</a>
		<a href="javascript:void(0)">JS</a>
		<a href="MAILTO:test@example.com">Mail</a>
	</body></html>`)

	resFast := tc.Process(smallHTML, base, []string{".pdf"})
	if resFast.Path != FastPath {
		t.Fatalf("expected FastPath for small index page, got %v", resFast.Path)
	}
	if len(resFast.URLs) != 1 || resFast.URLs[0] != "https://example.com/section/sub/page.html" {
		t.Fatalf("unexpected FastPath URLs: %+v", resFast.URLs)
	}
	if len(resFast.DocumentURLs) != 1 || resFast.DocumentURLs[0] != "https://example.com/papers/guide.pdf?v=2" {
		t.Fatalf("unexpected FastPath DocumentURLs: %+v", resFast.DocumentURLs)
	}

	paperURL, _ := url.Parse("https://example.com/publications/2026")
	slowHTML := []byte(`<html><head><title>Research Papers</title>
		<link rel="alternate" href="/files/paper_link.pdf">
		<link rel="stylesheet" href="/style.css">
	</head><body>
		<iframe src="/embedded/viewer.html"></iframe>
		<object data="/files/embedded.pdf"></object>
	</body></html>`)

	resSlow := tc.Process(slowHTML, paperURL, []string{".pdf"})
	if resSlow.Path != SlowPath {
		t.Fatalf("expected SlowPath for /publications URL, got %v", resSlow.Path)
	}
	if resSlow.PageTitle != "Research Papers" {
		t.Fatalf("unexpected page title: %q", resSlow.PageTitle)
	}
	if len(resSlow.DocumentURLs) != 2 {
		t.Fatalf("expected 2 SlowPath documents, got %+v", resSlow.DocumentURLs)
	}
	if len(resSlow.URLs) != 1 || resSlow.URLs[0] != "https://example.com/embedded/viewer.html" {
		t.Fatalf("unexpected SlowPath URLs: %+v", resSlow.URLs)
	}
}

func TestSanitizeFilename(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"report.pdf", "report.pdf"},
		{"../../etc/passwd", "passwd.pdf"},
		{`..\..\win\evil.pdf`, "evil.pdf"},
		{"file:with?bad*chars.pdf", "file_with_bad_chars.pdf"},
		{"a." + strings.Repeat("x", 220), ""}, // check bounds & safety only
	}
	for _, tc := range cases {
		got := sanitizeFilename(tc.in, ".pdf")
		if got == "" || len(got) > 180 {
			t.Fatalf("sanitizeFilename(%q) invalid length: %q", tc.in, got)
		}
		if strings.Contains(got, "/") || strings.Contains(got, "\\") || strings.Contains(got, "..") {
			t.Fatalf("sanitizeFilename(%q) unsafe path: %q", tc.in, got)
		}
		if tc.want != "" && got != tc.want {
			t.Fatalf("sanitizeFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSpidexEndToEnd(t *testing.T) {
	pdfA := []byte("%PDF-1.4\n%unique content A\n%%EOF\n")
	pdfB := []byte("%PDF-1.7\n%unique content B\n%%EOF\n")
	var retryOnce atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("User-agent: *\nDisallow: /private/\n"))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body>
				<a href="/paperA.pdf?dl=1">Paper A</a>
				<a href="/paperA_copy.pdf">Duplicate of A</a>
				<a href="/fake.pdf">HTML disguised as PDF</a>
				<a href="/publications/page2">Page 2</a>
				<a href="/private/secret">Blocked by robots</a>
			</body></html>`))
		case "/publications/page2":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Pubs</title></head><body>
				<a href="/dynamic-doc">Extensionless PDF</a>
			</body></html>`))
		case "/private/secret":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="/secret.pdf">Secret</a></body></html>`))
		case "/paperA.pdf":
			if retryOnce.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdfA)
		case "/paperA_copy.pdf":
			// Exact duplicate content of paperA.pdf — must be deduplicated by SHA-256!
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdfA)
		case "/dynamic-doc":
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Type", "application/pdf")
				w.Header().Set("Content-Disposition", `attachment; filename="paperB.pdf"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Disposition", `attachment; filename="paperB.pdf"`)
			_, _ = w.Write(pdfB)
		case "/fake.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Not a PDF</body></html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	cfg := DefaultConfig()
	cfg.StartURL = srv.URL
	cfg.OutputDir = filepath.Join(tmp, "out")
	cfg.LogDir = filepath.Join(tmp, "logs")
	cfg.MaxDepth = 3
	cfg.CrawlWorkers = 4
	cfg.InitialDLWorkers = 4
	cfg.MaxDLWorkers = 8
	cfg.RequestsPerSec = 0 // unlimited in unit test
	cfg.PoliteDelay = 0
	cfg.RandomJitter = 0
	cfg.RetryBackoff = 50 * time.Millisecond
	cfg.ProbeHead = true
	cfg.RespectRobots = true
	cfg.StrictPDF = true
	cfg.DedupByHash = true
	cfg.StatusInterval = 10 * time.Second

	spidex, err := NewSpidex(cfg)
	if err != nil {
		t.Fatalf("NewSpidex failed: %v", err)
	}
	defer spidex.Close()

	if err := spidex.Run(); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	pages, _, dlOK, dlDup, dlFail, bytesDL := spidex.Stats()
	if pages != 2 {
		t.Errorf("expected 2 pages crawled (/ and /publications/page2, skipping /private/secret), got %d", pages)
	}
	if dlOK != 2 {
		t.Errorf("expected 2 unique PDFs saved (paperA + paperB), got %d", dlOK)
	}
	if dlDup != 1 {
		t.Errorf("expected 1 SHA-256 duplicate skipped, got %d", dlDup)
	}
	if dlFail != 0 {
		t.Errorf("expected 0 download failures, got %d", dlFail)
	}
	if bytesDL != int64(len(pdfA)+len(pdfB)) {
		t.Errorf("expected %d bytes downloaded, got %d", len(pdfA)+len(pdfB), bytesDL)
	}
	if spidex.metrics.DLInvalid.Load() != 1 {
		t.Errorf("expected 1 invalid PDF (fake.pdf), got %d", spidex.metrics.DLInvalid.Load())
	}

	entries, err := os.ReadDir(cfg.OutputDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 files in output dir, got %d", len(entries))
	}
}

func TestTokenBucketCancel(t *testing.T) {
	tb := NewTokenBucket(0.1, 1) // 1 token per 10s
	if err := tb.Wait(context.Background()); err != nil {
		t.Fatalf("first token should succeed immediately: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := tb.Wait(ctx); err == nil {
		t.Fatal("expected context deadline exceeded waiting for second token")
	}
}

func TestJSONStreamAndControl(t *testing.T) {
	pdf := []byte("%PDF-1.4\n%stream test\n%%EOF\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="/sample.pdf">Sample</a></body></html>`))
		case "/sample.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdf)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.StartURL = srv.URL
	cfg.OutputDir = t.TempDir()
	cfg.EnableLogs = false
	cfg.JSONStream = true
	cfg.StatusInterval = 50 * time.Millisecond
	cfg.RequestsPerSec = 0
	cfg.PoliteDelay = 0
	cfg.RandomJitter = 0

	spidex, err := NewSpidex(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer spidex.Close()

	var out bytes.Buffer
	spidex.eventOut = &out
	spidex.controlIn = strings.NewReader("")

	// Verify pause/resume/scale control command handling directly
	spidex.handleControlCommand("pause")
	if !spidex.paused.Load() {
		t.Fatal("expected paused=true after pause command")
	}
	spidex.handleControlCommand("resume")
	if spidex.paused.Load() {
		t.Fatal("expected paused=false after resume command")
	}

	spidex.PrintBanner()
	if err := spidex.Run(); err != nil {
		t.Fatal(err)
	}
	spidex.PrintSummary()

	seenTypes := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var ev StreamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		seenTypes[ev.Type] = true
	}
	for _, required := range []string{"banner", "download", "summary", "control"} {
		if !seenTypes[required] {
			t.Errorf("expected NDJSON event type %q, saw %+v", required, seenTypes)
		}
	}
}
