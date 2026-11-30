// Spidex is a high-throughput, zero-dependency monolithic Go web crawler and
// document harvester consolidating multi-NIC load balancing, two-tier adaptive
// HTML tokenization, Bloom-filter deduplication, HyperLogLog cardinality
// estimation, single-pass SHA-256 content deduplication, dynamic worker
// auto-scaling, and goroutine watchdog protection into a single binary.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/bits"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Build metadata injected at compile time via -ldflags.
var (
	Version   = "1.1.0"
	Commit    = "dev"
	BuildDate = "unknown"
)

// Sentinel errors for download classification.
var (
	ErrDuplicateFile = errors.New("duplicate file content")
	ErrInvalidPDF    = errors.New("invalid PDF content")
	ErrSizeMismatch  = errors.New("content length mismatch")
)

// =============================================================================
// 1. CONFIGURATION
// =============================================================================

// Config holds all runtime settings for the monolithic Spidex crawler.
type Config struct {
	StartURL         string
	OutputDir        string
	LogDir           string
	MaxDepth         int
	CrawlWorkers     int
	InitialDLWorkers int
	MaxDLWorkers     int
	QueueSize        int
	RequestsPerSec   float64
	PoliteDelay      time.Duration
	RandomJitter     time.Duration
	RequestTimeout   time.Duration
	DownloadTimeout  time.Duration
	HeadTimeout      time.Duration
	MaxRetries       int
	RetryBackoff     time.Duration
	MaxRetryAfter    time.Duration
	MaxHTMLBytes     int64
	MaxDocBytes      int64
	CopyBufferBytes  int
	Extensions       []string
	SameDomain       bool
	AllowSubdomains  bool
	ExcludePattern   string
	ProbeHead        bool
	StrictPDF        bool
	DedupByHash      bool
	RespectRobots    bool
	InsecureTLS      bool
	MultiNIC         bool
	SelectedNICs     []string
	BloomCapacity    uint64
	BloomHashCount   uint64
	FastPathMaxBytes int
	SlowPathMinBytes int
	MaxGoroutines    int
	ScaleThreshold   float64
	ScaleInterval    time.Duration
	StatusInterval   time.Duration
	GCPercent        int
	UserAgent        string
	Verbose          bool
	EnableLogs       bool
	JSONStream       bool
}

// DefaultConfig returns a balanced, production-safe configuration.
func DefaultConfig() Config {
	return Config{
		OutputDir:        "downloads",
		LogDir:           "logs",
		MaxDepth:         5,
		CrawlWorkers:     8,
		InitialDLWorkers: 8,
		MaxDLWorkers:     64,
		QueueSize:        20000,
		RequestsPerSec:   10,
		PoliteDelay:      50 * time.Millisecond,
		RandomJitter:     25 * time.Millisecond,
		RequestTimeout:   20 * time.Second,
		DownloadTimeout:  60 * time.Second,
		HeadTimeout:      5 * time.Second,
		MaxRetries:       2,
		RetryBackoff:     1 * time.Second,
		MaxRetryAfter:    60 * time.Second,
		MaxHTMLBytes:     10 * 1024 * 1024,  // 10 MB HTML cap
		MaxDocBytes:      500 * 1024 * 1024, // 500 MB document cap
		CopyBufferBytes:  256 * 1024,        // 256 KB pooled copy buffer
		Extensions:       []string{".pdf"},
		SameDomain:       true,
		AllowSubdomains:  true,
		ExcludePattern:   `(?i)(login|signup|logout|/search|/cart|/my-account)`,
		ProbeHead:        false,
		StrictPDF:        true,
		DedupByHash:      true,
		RespectRobots:    false,
		InsecureTLS:      false,
		MultiNIC:         false,
		BloomCapacity:    2_000_000,
		BloomHashCount:   7,
		FastPathMaxBytes: 100 * 1024,
		SlowPathMinBytes: 500 * 1024,
		MaxGoroutines:    5000,
		ScaleThreshold:   0.70,
		ScaleInterval:    2 * time.Second,
		StatusInterval:   4 * time.Second,
		GCPercent:        150,
		UserAgent:        fmt.Sprintf("Spidex/%s (+https://github.com/danindiana/spidex-crawler)", Version),
		Verbose:          false,
		EnableLogs:       true,
	}
}

// Validate normalizes and verifies configuration parameters.
func (c *Config) Validate() error {
	c.StartURL = strings.TrimSpace(c.StartURL)
	if c.StartURL == "" {
		return errors.New("starting URL cannot be empty")
	}
	if !strings.HasPrefix(c.StartURL, "http://") && !strings.HasPrefix(c.StartURL, "https://") {
		c.StartURL = "https://" + strings.TrimPrefix(c.StartURL, "//")
	}
	parsed, err := url.Parse(c.StartURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("invalid starting URL: %q", c.StartURL)
	}
	c.StartURL = parsed.String()

	if c.OutputDir == "" {
		c.OutputDir = "downloads"
	}
	if c.CrawlWorkers <= 0 {
		c.CrawlWorkers = 4
	}
	if c.InitialDLWorkers <= 0 {
		c.InitialDLWorkers = 4
	}
	if c.MaxDLWorkers < c.InitialDLWorkers {
		c.MaxDLWorkers = c.InitialDLWorkers
	}
	if c.QueueSize <= 0 {
		c.QueueSize = 10000
	}
	if c.CopyBufferBytes <= 0 {
		c.CopyBufferBytes = 256 * 1024
	}
	if c.BloomCapacity < 1024 {
		c.BloomCapacity = 1024
	}
	if c.BloomHashCount == 0 {
		c.BloomHashCount = 5
	}
	if c.MaxGoroutines < 100 {
		c.MaxGoroutines = 500
	}
	if c.ScaleInterval <= 0 {
		c.ScaleInterval = 2 * time.Second
	}
	if c.StatusInterval <= 0 {
		c.StatusInterval = 4 * time.Second
	}
	if c.MaxRetryAfter <= 0 {
		c.MaxRetryAfter = 60 * time.Second
	}

	var exts []string
	for _, raw := range c.Extensions {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		exts = append(exts, e)
	}
	if len(exts) == 0 {
		exts = []string{".pdf"}
	}
	c.Extensions = exts

	return nil
}

// =============================================================================
// 2. PROBABILISTIC DATA STRUCTURES (BLOOM FILTER + HYPERLOGLOG)
// =============================================================================

// BloomFilter is a thread-safe bitset Bloom filter using double hashing
// (FNV-1a + FNV-1 64-bit) for O(1) URL deduplication with minimal RAM.
type BloomFilter struct {
	mu    sync.RWMutex
	bits  []uint64
	m     uint64 // total bits
	k     uint64 // number of hash probes
	count uint64 // approximate insertions
}

// NewBloomFilter creates a BloomFilter sized for capacity items with k hashes.
// Allocates ~10 bits per expected item (~1% false positive rate at k=7).
func NewBloomFilter(capacity, k uint64) *BloomFilter {
	if capacity < 64 {
		capacity = 64
	}
	if k == 0 {
		k = 7
	}
	numBits := capacity * 10
	words := (numBits + 63) / 64
	return &BloomFilter{
		bits: make([]uint64, words),
		m:    words * 64,
		k:    k,
	}
}

func bloomHashes(data []byte) (uint64, uint64) {
	h1 := fnv.New64a()
	_, _ = h1.Write(data)
	sum1 := h1.Sum64()

	h2 := fnv.New64()
	_, _ = h2.Write(data)
	sum2 := h2.Sum64()
	if sum2 == 0 {
		sum2 = 0x9e3779b97f4a7c15
	}
	return sum1, sum2
}

// TestAndAdd atomically checks membership and inserts data if absent.
// Returns true if data was already present (probably), false if newly inserted.
func (bf *BloomFilter) TestAndAdd(data []byte) bool {
	h1, h2 := bloomHashes(data)
	bf.mu.Lock()
	defer bf.mu.Unlock()

	present := true
	for i := uint64(0); i < bf.k; i++ {
		idx := (h1 + i*h2) % bf.m
		word := idx / 64
		mask := uint64(1) << (idx % 64)
		if bf.bits[word]&mask == 0 {
			present = false
			bf.bits[word] |= mask
		}
	}
	if !present {
		bf.count++
	}
	return present
}

// Test checks whether data is probably in the Bloom filter.
func (bf *BloomFilter) Test(data []byte) bool {
	h1, h2 := bloomHashes(data)
	bf.mu.RLock()
	defer bf.mu.RUnlock()

	for i := uint64(0); i < bf.k; i++ {
		idx := (h1 + i*h2) % bf.m
		if bf.bits[idx/64]&(uint64(1)<<(idx%64)) == 0 {
			return false
		}
	}
	return true
}

// Count returns the number of unique insertions recorded.
func (bf *BloomFilter) Count() uint64 {
	bf.mu.RLock()
	defer bf.mu.RUnlock()
	return bf.count
}

// MemoryBytes returns the backing bitset memory footprint in bytes.
func (bf *BloomFilter) MemoryBytes() uint64 {
	return uint64(len(bf.bits)) * 8
}

// HyperLogLog implements a thread-safe 14-bit precision HyperLogLog sketch
// (m = 16,384 registers = 16 KB RAM, ~0.81% standard error).
type HyperLogLog struct {
	mu        sync.RWMutex
	precision uint8
	m         uint64
	registers []uint8
}

// NewHyperLogLog14 creates a 14-bit precision HyperLogLog estimator.
func NewHyperLogLog14() *HyperLogLog {
	const p = 14
	m := uint64(1) << p
	return &HyperLogLog{
		precision: p,
		m:         m,
		registers: make([]uint8, m),
	}
}

// Insert hashes data and updates the HyperLogLog sketch.
func (h *HyperLogLog) Insert(data []byte) {
	sum := sha256.Sum256(data)
	val := binary.BigEndian.Uint64(sum[:8])
	idx := val >> (64 - h.precision)
	rem := (val << h.precision) | (uint64(1) << (h.precision - 1))
	rank := uint8(bits.LeadingZeros64(rem)) + 1

	h.mu.Lock()
	if rank > h.registers[idx] {
		h.registers[idx] = rank
	}
	h.mu.Unlock()
}

// Estimate returns the approximate distinct cardinality.
func (h *HyperLogLog) Estimate() uint64 {
	h.mu.RLock()
	var sum float64
	var zeros float64
	for _, v := range h.registers {
		sum += math.Pow(2, -float64(v))
		if v == 0 {
			zeros++
		}
	}
	h.mu.RUnlock()

	mf := float64(h.m)
	alpha := 0.7213 / (1.0 + 1.079/mf)
	est := alpha * mf * mf / sum

	// Linear counting small-range correction
	if est <= 2.5*mf && zeros > 0 {
		est = mf * math.Log(mf/zeros)
	}
	return uint64(math.Round(est))
}

// =============================================================================
// 3. TOKEN-BUCKET RATE LIMITER
// =============================================================================

// TokenBucket implements a context-aware, leak-free token-bucket rate limiter.
type TokenBucket struct {
	mu        sync.Mutex
	rate      float64 // tokens per second
	burst     float64
	tokens    float64
	lastCheck time.Time
}

// NewTokenBucket creates a TokenBucket allowing rps requests per second.
// If rps <= 0, Wait is a no-op (unlimited).
func NewTokenBucket(rps float64, burst int) *TokenBucket {
	if burst < 1 {
		burst = 1
	}
	return &TokenBucket{
		rate:      rps,
		burst:     float64(burst),
		tokens:    float64(burst),
		lastCheck: time.Now(),
	}
}

// Wait blocks until one token is available or ctx is cancelled.
func (tb *TokenBucket) Wait(ctx context.Context) error {
	if tb == nil || tb.rate <= 0 {
		return nil
	}
	for {
		tb.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(tb.lastCheck).Seconds()
		tb.lastCheck = now
		tb.tokens += elapsed * tb.rate
		if tb.tokens > tb.burst {
			tb.tokens = tb.burst
		}
		if tb.tokens >= 1.0 {
			tb.tokens -= 1.0
			tb.mu.Unlock()
			return nil
		}
		needed := (1.0 - tb.tokens) / tb.rate
		tb.mu.Unlock()

		waitDur := time.Duration(needed * float64(time.Second))
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// =============================================================================
// 4. MULTI-NIC NETWORK MANAGER
// =============================================================================

// NetworkInterface describes a discovered network interface and its bound clients.
type NetworkInterface struct {
	Name    string
	IP      string
	Speed   string
	Clients []*http.Client
}

// NetworkManager manages HTTP clients across one or more network interfaces.
type NetworkManager struct {
	interfaces  []NetworkInterface
	allClients  []*http.Client
	clientIndex atomic.Uint64
}

// NewNetworkManager initializes HTTP clients, optionally binding across active NICs.
func NewNetworkManager(cfg Config) *NetworkManager {
	nm := &NetworkManager{}

	if cfg.MultiNIC {
		detected := detectActiveInterfaces(cfg.SelectedNICs)
		for _, nic := range detected {
			clients := make([]*http.Client, 4)
			for i := range clients {
				clients[i] = buildHTTPClient(nic.IP, cfg)
			}
			nic.Clients = clients
			nm.interfaces = append(nm.interfaces, nic)
			nm.allClients = append(nm.allClients, clients...)
		}
	}

	// Always fall back to default routing if MultiNIC is disabled or no NICs matched.
	if len(nm.allClients) == 0 {
		defaultClients := make([]*http.Client, 4)
		for i := range defaultClients {
			defaultClients[i] = buildHTTPClient("", cfg)
		}
		nm.interfaces = []NetworkInterface{{
			Name:    "default",
			IP:      "auto",
			Speed:   "auto",
			Clients: defaultClients,
		}}
		nm.allClients = defaultClients
	}

	return nm
}

// NextClient returns the next HTTP client in round-robin order.
func (nm *NetworkManager) NextClient() *http.Client {
	idx := nm.clientIndex.Add(1) - 1
	return nm.allClients[int(idx)%len(nm.allClients)]
}

// ClientForInterface returns a client bound to the given interface index.
func (nm *NetworkManager) ClientForInterface(ifaceIdx, slot int) *http.Client {
	iface := nm.interfaces[ifaceIdx%len(nm.interfaces)]
	return iface.Clients[slot%len(iface.Clients)]
}

// InterfaceCount returns the number of active configured interfaces.
func (nm *NetworkManager) InterfaceCount() int {
	return len(nm.interfaces)
}

// Interfaces returns a snapshot of configured interfaces.
func (nm *NetworkManager) Interfaces() []NetworkInterface {
	return nm.interfaces
}

// CloseIdleConnections releases idle pooled connections across all clients.
func (nm *NetworkManager) CloseIdleConnections() {
	for _, c := range nm.allClients {
		c.CloseIdleConnections()
	}
}

func detectActiveInterfaces(filterNames []string) []NetworkInterface {
	allowed := make(map[string]bool, len(filterNames))
	for _, n := range filterNames {
		n = strings.TrimSpace(n)
		if n != "" {
			allowed[n] = true
		}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var result []NetworkInterface
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 ||
			iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagRunning == 0 {
			continue
		}
		if len(allowed) > 0 && !allowed[iface.Name] {
			continue
		}
		if len(allowed) == 0 && (strings.Contains(iface.Name, "docker") ||
			strings.Contains(iface.Name, "vir") ||
			strings.Contains(iface.Name, "br-") ||
			strings.Contains(iface.Name, "veth") ||
			strings.Contains(iface.Name, "tun")) {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				if ip4 := ipnet.IP.To4(); ip4 != nil {
					result = append(result, NetworkInterface{
						Name:  iface.Name,
						IP:    ip4.String(),
						Speed: detectInterfaceSpeed(iface.Name),
					})
					break
				}
			}
		}
	}
	return result
}

func detectInterfaceSpeed(ifname string) string {
	data, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/speed", ifname))
	if err == nil {
		if mbps, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && mbps > 0 {
			if mbps >= 1000 {
				return fmt.Sprintf("%dGbE", mbps/1000)
			}
			return fmt.Sprintf("%dMbE", mbps)
		}
	}
	return "Unknown"
}

func buildHTTPClient(localIP string, cfg Config) *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if localIP != "" {
		if addr, err := net.ResolveIPAddr("ip", localIP); err == nil {
			dialer.LocalAddr = &net.TCPAddr{IP: addr.IP}
		}
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   16,
		MaxConnsPerHost:       32,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.RequestTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled opt-in flag
		},
	}

	return &http.Client{
		Transport: transport,
		Timeout:   cfg.DownloadTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
	}
}

// =============================================================================
// 5. TWO-TIER ADAPTIVE HTML TOKENIZER
// =============================================================================

// PathDecision indicates whether a page is routed to the fast byte-scanner or
// the thorough structured HTML analyzer.
type PathDecision int

const (
	FastPath PathDecision = iota
	SlowPath
)

// TokenizeResult holds extracted links, discovered documents, and page metadata.
type TokenizeResult struct {
	Path         PathDecision
	URLs         []string
	DocumentURLs []string
	PageTitle    string
	LinkDensity  float64
	ProcessingUs uint64
}

// TokenizerCoordinator routes pages adaptively between FastPath and SlowPath.
type TokenizerCoordinator struct {
	fastSizeLimit int
	slowSizeLimit int

	fastPages   atomic.Uint64
	fastTotalUs atomic.Uint64
	fastLinks   atomic.Uint64

	slowPages   atomic.Uint64
	slowTotalUs atomic.Uint64
	slowLinks   atomic.Uint64
	slowDocs    atomic.Uint64
}

// NewTokenizerCoordinator creates a two-tier HTML tokenizer coordinator.
func NewTokenizerCoordinator(fastLimit, slowLimit int) *TokenizerCoordinator {
	if fastLimit <= 0 {
		fastLimit = 100 * 1024
	}
	if slowLimit < fastLimit {
		slowLimit = fastLimit * 5
	}
	return &TokenizerCoordinator{
		fastSizeLimit: fastLimit,
		slowSizeLimit: slowLimit,
	}
}

// Decide chooses FastPath or SlowPath using page size and URL heuristics.
func (tc *TokenizerCoordinator) Decide(pageURL *url.URL, bodySize int) PathDecision {
	if bodySize > tc.slowSizeLimit {
		return SlowPath
	}
	if pageURL != nil {
		uLower := strings.ToLower(pageURL.String())
		if strings.Contains(uLower, "/document") ||
			strings.Contains(uLower, "/paper") ||
			strings.Contains(uLower, "/publication") ||
			strings.Contains(uLower, "/research") ||
			strings.Contains(uLower, "/library") ||
			pageURL.RawQuery != "" {
			return SlowPath
		}
		if bodySize < tc.fastSizeLimit {
			return FastPath
		}
		if strings.Contains(uLower, "/sitemap") ||
			strings.Contains(uLower, "/archive") ||
			strings.Contains(uLower, "/category") ||
			strings.Contains(uLower, "/index") ||
			strings.Contains(uLower, "/list") {
			return FastPath
		}
		if len(strings.Split(strings.Trim(pageURL.Path, "/"), "/")) <= 2 {
			return FastPath
		}
	}
	return SlowPath
}

// Process routes htmlBytes through FastPath or SlowPath and deduplicates links per page.
func (tc *TokenizerCoordinator) Process(htmlBytes []byte, baseURL *url.URL, extensions []string) TokenizeResult {
	decision := tc.Decide(baseURL, len(htmlBytes))
	if decision == FastPath {
		return tc.processFastPath(htmlBytes, baseURL, extensions)
	}
	return tc.processSlowPath(htmlBytes, baseURL, extensions)
}

// processFastPath performs zero-DOM byte-level href extraction with data-href guard.
func (tc *TokenizerCoordinator) processFastPath(htmlBytes []byte, baseURL *url.URL, extensions []string) TokenizeResult {
	start := time.Now()
	seen := make(map[string]struct{}, 64)
	var urls []string
	var docs []string

	n := len(htmlBytes)
	for i := 0; i < n-5; i++ {
		if !matchesAttr(htmlBytes, i, "href=") {
			continue
		}
		i += 5
		for i < n && (htmlBytes[i] == ' ' || htmlBytes[i] == '\t') {
			i++
		}
		var quote byte
		if i < n && (htmlBytes[i] == '"' || htmlBytes[i] == '\'') {
			quote = htmlBytes[i]
			i++
		}
		valStart := i
		for i < n {
			c := htmlBytes[i]
			if quote != 0 {
				if c == quote {
					break
				}
			} else if c == ' ' || c == '>' || c == '\t' || c == '\n' || c == '\r' {
				break
			}
			i++
		}
		if i > valStart {
			raw := strings.TrimSpace(string(htmlBytes[valStart:i]))
			resolved := resolveAndCleanURL(raw, baseURL)
			if resolved == "" {
				continue
			}
			if _, dup := seen[resolved]; dup {
				continue
			}
			seen[resolved] = struct{}{}
			if isDocumentURL(resolved, extensions) {
				docs = append(docs, resolved)
			} else {
				urls = append(urls, resolved)
			}
		}
	}

	us := uint64(time.Since(start).Microseconds())
	tc.fastPages.Add(1)
	tc.fastTotalUs.Add(us)
	tc.fastLinks.Add(uint64(len(urls) + len(docs)))

	return TokenizeResult{
		Path:         FastPath,
		URLs:         urls,
		DocumentURLs: docs,
		ProcessingUs: us,
	}
}

var (
	slowTagAttrRe = regexp.MustCompile(`(?is)<(a|area|embed|iframe|object|link)\b([^>]*)>`)
	attrKVRe      = regexp.MustCompile(`(?is)\b(href|src|data)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	titleTagRe    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

// processSlowPath extracts links from <a>, <area>, <embed>, <iframe>, <object>, <link>
// tags as well as <title> and link density metrics.
func (tc *TokenizerCoordinator) processSlowPath(htmlBytes []byte, baseURL *url.URL, extensions []string) TokenizeResult {
	start := time.Now()
	seen := make(map[string]struct{}, 128)
	var urls []string
	var docs []string

	var title string
	if m := titleTagRe.FindSubmatch(htmlBytes); len(m) > 1 {
		title = strings.TrimSpace(string(m[1]))
	}

	tags := slowTagAttrRe.FindAllSubmatch(htmlBytes, -1)
	for _, tag := range tags {
		tagName := strings.ToLower(string(tag[1]))
		attrs := attrKVRe.FindAllSubmatch(tag[2], -1)
		for _, kv := range attrs {
			var raw string
			switch {
			case len(kv[2]) > 0:
				raw = string(kv[2])
			case len(kv[3]) > 0:
				raw = string(kv[3])
			case len(kv[4]) > 0:
				raw = string(kv[4])
			}
			resolved := resolveAndCleanURL(raw, baseURL)
			if resolved == "" {
				continue
			}
			// For <link> tags, only follow document links (avoid stylesheets/icons).
			if tagName == "link" && !isDocumentURL(resolved, extensions) {
				continue
			}
			if _, dup := seen[resolved]; dup {
				continue
			}
			seen[resolved] = struct{}{}
			if isDocumentURL(resolved, extensions) {
				docs = append(docs, resolved)
			} else if tagName == "a" || tagName == "area" || tagName == "iframe" {
				urls = append(urls, resolved)
			}
		}
	}

	var density float64
	if kb := float64(len(htmlBytes)) / 1024.0; kb > 0 {
		density = float64(len(urls)+len(docs)) / kb
	}

	us := uint64(time.Since(start).Microseconds())
	tc.slowPages.Add(1)
	tc.slowTotalUs.Add(us)
	tc.slowLinks.Add(uint64(len(urls) + len(docs)))
	tc.slowDocs.Add(uint64(len(docs)))

	return TokenizeResult{
		Path:         SlowPath,
		URLs:         urls,
		DocumentURLs: docs,
		PageTitle:    title,
		LinkDensity:  density,
		ProcessingUs: us,
	}
}

func matchesAttr(html []byte, i int, needle string) bool {
	if i+len(needle) > len(html) {
		return false
	}
	if i > 0 {
		prev := html[i-1]
		if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' {
			return false
		}
	}
	for j := 0; j < len(needle); j++ {
		c := html[i+j]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != needle[j] {
			return false
		}
	}
	return true
}

// TokenizerStats summarizes two-tier tokenizer routing and latency performance.
type TokenizerStats struct {
	FastPages   uint64
	FastAvgUs   uint64
	FastLinks   uint64
	SlowPages   uint64
	SlowAvgUs   uint64
	SlowLinks   uint64
	SlowDocs    uint64
	FastPercent float64
}

// Stats returns a snapshot of tokenizer telemetry.
func (tc *TokenizerCoordinator) Stats() TokenizerStats {
	fp := tc.fastPages.Load()
	sp := tc.slowPages.Load()
	s := TokenizerStats{
		FastPages: fp,
		FastLinks: tc.fastLinks.Load(),
		SlowPages: sp,
		SlowLinks: tc.slowLinks.Load(),
		SlowDocs:  tc.slowDocs.Load(),
	}
	if fp > 0 {
		s.FastAvgUs = tc.fastTotalUs.Load() / fp
	}
	if sp > 0 {
		s.SlowAvgUs = tc.slowTotalUs.Load() / sp
	}
	if total := fp + sp; total > 0 {
		s.FastPercent = float64(fp) / float64(total) * 100.0
	}
	return s
}

// =============================================================================
// 6. URL NORMALIZATION, DOCUMENT DETECTION & FILENAME SAFETY
// =============================================================================

func resolveAndCleanURL(raw string, base *url.URL) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || raw[0] == '#' {
		return ""
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(lower, "data:") {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	var resolved *url.URL
	if base != nil {
		resolved = base.ResolveReference(ref)
	} else {
		resolved = ref
	}
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return ""
	}
	if resolved.Host == "" {
		return ""
	}
	resolved.Fragment = ""
	return resolved.String()
}

// normalizeForDedup canonicalizes scheme/host casing and drops fragments while
// preserving ports and meaningful query parameters.
func normalizeForDedup(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	if port := u.Port(); port != "" {
		u.Host = host + ":" + port
	} else {
		u.Host = host
	}
	u.Fragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func isDocumentURL(rawURL string, extensions []string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	q := strings.ToLower(u.RawQuery)
	for _, ext := range extensions {
		if strings.HasSuffix(p, ext) || strings.Contains(q, ext) {
			return true
		}
	}
	return false
}

func hasPDFMagicBytes(head []byte) bool {
	if len(head) < 5 {
		return false
	}
	limit := 512
	if len(head) < limit {
		limit = len(head)
	}
	return bytes.Contains(head[:limit], []byte("%PDF-"))
}

func isLikelyHTML(head []byte) bool {
	i := 0
	if len(head) >= 3 && head[0] == 0xEF && head[1] == 0xBB && head[2] == 0xBF {
		i = 3
	}
	for i < len(head) && (head[i] == ' ' || head[i] == '\t' || head[i] == '\r' || head[i] == '\n') {
		i++
	}
	if i >= len(head) || head[i] != '<' {
		return false
	}
	end := i + 64
	if end > len(head) {
		end = len(head)
	}
	s := strings.ToLower(string(head[i:end]))
	return strings.HasPrefix(s, "<!doctype html") ||
		strings.HasPrefix(s, "<html") ||
		strings.HasPrefix(s, "<head") ||
		strings.HasPrefix(s, "<body") ||
		strings.HasPrefix(s, "<!--")
}

func headerSaysPDF(h http.Header) bool {
	ct := strings.TrimSpace(h.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		lower := strings.ToLower(ct)
		return strings.Contains(lower, "application/pdf") || strings.Contains(lower, "application/x-pdf")
	}
	mediaType = strings.ToLower(mediaType)
	return mediaType == "application/pdf" || mediaType == "application/x-pdf"
}

func decodeRFC5987(v string) string {
	if parts := strings.SplitN(v, "''", 2); len(parts) == 2 {
		v = parts[1]
	}
	if dec, err := url.QueryUnescape(v); err == nil && dec != "" {
		return dec
	}
	return v
}

func extractDispositionFilename(h http.Header) string {
	cd := strings.TrimSpace(h.Get("Content-Disposition"))
	if cd == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(cd)
	if err == nil {
		if v := params["filename*"]; v != "" {
			return decodeRFC5987(strings.TrimSpace(v))
		}
		if v := params["filename"]; v != "" {
			return strings.TrimSpace(v)
		}
		return ""
	}
	lower := strings.ToLower(cd)
	for _, key := range []string{"filename*=", "filename="} {
		if idx := strings.Index(lower, key); idx >= 0 {
			v := strings.TrimSpace(cd[idx+len(key):])
			if semi := strings.Index(v, ";"); semi >= 0 {
				v = v[:semi]
			}
			v = strings.Trim(v, `"' `)
			if key == "filename*=" {
				return decodeRFC5987(v)
			}
			return v
		}
	}
	return ""
}

// sanitizeFilename strips path separators and unsafe characters to prevent path traversal.
func sanitizeFilename(name, defaultExt string) string {
	name = strings.TrimSpace(name)
	if unescaped, err := url.QueryUnescape(name); err == nil {
		name = unescaped
	}
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	if name == "" || name == "." || name == "/" || name == ".." {
		name = fmt.Sprintf("document_%d%s", time.Now().UnixNano(), defaultExt)
	}
	for _, ch := range []string{"/", "\\", ":", "*", "?", "\"", "<", ">", "|", "\x00"} {
		name = strings.ReplaceAll(name, ch, "_")
	}
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), "_")
	name = strings.Trim(name, ". ")
	if name == "" {
		name = fmt.Sprintf("document_%d%s", time.Now().UnixNano(), defaultExt)
	}
	if defaultExt != "" && !strings.Contains(name, ".") {
		name += defaultExt
	}
	const maxLen = 180
	if len(name) > maxLen {
		ext := filepath.Ext(name)
		if len(ext) >= maxLen {
			name = name[:maxLen]
		} else {
			name = name[:maxLen-len(ext)] + ext
		}
	}
	return name
}

func pickDownloadFilename(docURL string, headers http.Header) string {
	if cdName := extractDispositionFilename(headers); cdName != "" {
		return sanitizeFilename(cdName, ".pdf")
	}
	u, err := url.Parse(docURL)
	if err == nil {
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			return sanitizeFilename(base, ".pdf")
		}
	}
	return fmt.Sprintf("document_%d.pdf", time.Now().UnixNano())
}

// =============================================================================
// 7. BUFFERED LOG WRITER
// =============================================================================

// BufferedLog provides mutex-protected buffered file logging with periodic flush
// and clean shutdown (avoiding per-URL goroutine/FD storms).
type BufferedLog struct {
	mu        sync.Mutex
	file      *os.File
	writer    *bufio.Writer
	stopChan  chan struct{}
	doneChan  chan struct{}
	closeOnce sync.Once
}

// NewBufferedLog opens path for append/create with a 64 KB buffer and 5s flusher.
func NewBufferedLog(filePath string) (*BufferedLog, error) {
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, err
	}
	bl := &BufferedLog{
		file:     f,
		writer:   bufio.NewWriterSize(f, 64*1024),
		stopChan: make(chan struct{}),
		doneChan: make(chan struct{}),
	}
	go bl.flusher()
	return bl, nil
}

func (bl *BufferedLog) flusher() {
	defer close(bl.doneChan)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-bl.stopChan:
			return
		case <-ticker.C:
			bl.mu.Lock()
			if bl.writer != nil {
				_ = bl.writer.Flush()
			}
			bl.mu.Unlock()
		}
	}
}

// WriteLine appends line + newline to the buffered log.
func (bl *BufferedLog) WriteLine(line string) {
	if bl == nil {
		return
	}
	bl.mu.Lock()
	if bl.writer != nil {
		_, _ = bl.writer.WriteString(line)
		_ = bl.writer.WriteByte('\n')
	}
	bl.mu.Unlock()
}

// Close stops the background flusher, flushes pending bytes, and closes the file.
func (bl *BufferedLog) Close() error {
	if bl == nil {
		return nil
	}
	var err error
	bl.closeOnce.Do(func() {
		close(bl.stopChan)
		<-bl.doneChan
		bl.mu.Lock()
		defer bl.mu.Unlock()
		if bl.writer != nil {
			err = bl.writer.Flush()
			bl.writer = nil
		}
		if bl.file != nil {
			if cerr := bl.file.Close(); err == nil {
				err = cerr
			}
			bl.file = nil
		}
	})
	return err
}

// =============================================================================
// 8. SIMPLE ROBOTS.TXT CHECKER
// =============================================================================

type robotsCache struct {
	mu    sync.RWMutex
	rules map[string][]string // host -> disallowed prefixes
}

func newRobotsCache() *robotsCache {
	return &robotsCache{rules: make(map[string][]string)}
}

func (rc *robotsCache) IsAllowed(ctx context.Context, client *http.Client, target *url.URL, ua string) bool {
	hostKey := strings.ToLower(target.Scheme + "://" + target.Host)
	rc.mu.RLock()
	disallows, known := rc.rules[hostKey]
	rc.mu.RUnlock()

	if !known {
		disallows = rc.fetch(ctx, client, hostKey, ua)
		rc.mu.Lock()
		rc.rules[hostKey] = disallows
		rc.mu.Unlock()
	}

	p := target.Path
	if p == "" {
		p = "/"
	}
	for _, prefix := range disallows {
		if prefix != "" && strings.HasPrefix(p, prefix) {
			return false
		}
	}
	return true
}

func (rc *robotsCache) fetch(ctx context.Context, client *http.Client, hostKey, ua string) []string {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, hostKey+"/robots.txt", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", ua)
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var disallows []string
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 256*1024))
	applies := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "user-agent:") {
			agent := strings.TrimSpace(lower[len("user-agent:"):])
			applies = agent == "*" || strings.Contains(strings.ToLower(ua), agent)
		} else if applies && strings.HasPrefix(lower, "disallow:") {
			rule := strings.TrimSpace(line[len("disallow:"):])
			if rule != "" {
				disallows = append(disallows, rule)
			}
		}
	}
	return disallows
}

// =============================================================================
// 9. TELEMETRY & MONOLITHIC CRAWLER ENGINE
// =============================================================================

type crawlTask struct {
	URL   string
	Depth int
}

type downloadTask struct {
	URL         string
	Depth       int
	Retry       int
	InterfaceID int
}

// Metrics holds lock-free telemetry counters for live reporting and final summary.
type Metrics struct {
	StartTime       time.Time
	PagesCrawled    atomic.Int64
	LinksDiscovered atomic.Int64
	DroppedPages    atomic.Int64
	DroppedDLs      atomic.Int64
	DLAttempts      atomic.Int64
	DLSuccess       atomic.Int64
	DLFailed        atomic.Int64
	DLDuplicates    atomic.Int64
	DLInvalid       atomic.Int64
	DLRetries       atomic.Int64
	BytesDownloaded atomic.Int64
	HTTPErrors      atomic.Int64
	ActiveDLWorkers atomic.Int64
	PeakDLWorkers   atomic.Int64
	PeakGoroutines  atomic.Int64
}

func updatePeak(target *atomic.Int64, val int64) {
	for {
		peak := target.Load()
		if val <= peak || target.CompareAndSwap(peak, val) {
			return
		}
	}
}

// Spidex is the unified monolithic crawler and document harvester.
type Spidex struct {
	cfg       Config
	baseURL   *url.URL
	rootHost  string
	excludeRe *regexp.Regexp

	netMgr    *NetworkManager
	limiter   *TokenBucket
	tokenizer *TokenizerCoordinator
	bloom     *BloomFilter
	hll       *HyperLogLog
	robots    *robotsCache

	// State tracking
	dlStateMu    sync.Mutex
	dlPending    map[string]bool
	dlDone       map[string]bool
	fileHashes   map[string]string // sha256 -> saved filename
	headCache    sync.Map          // url -> bool (isPDF)
	copyBufPool  sync.Pool
	fileCreateMu sync.Mutex

	// Queues and synchronization
	crawlQueue    chan crawlTask
	dlQueues      []chan downloadTask
	priorityQueue chan downloadTask
	crawlWorkWg   sync.WaitGroup
	dlWorkWg      sync.WaitGroup
	workersWg     sync.WaitGroup
	bgWg          sync.WaitGroup
	nextIfaceIdx  atomic.Uint64

	// Logging & structured event streaming (for Ratatui TUI / external consumers)
	visitedLog  *BufferedLog
	downloadLog *BufferedLog
	eventOut    io.Writer
	eventMu     sync.Mutex
	controlIn   io.Reader

	// Pause/resume control
	paused atomic.Bool

	// Lifecycle
	ctx          context.Context
	cancel       context.CancelFunc
	shutdownOnce sync.Once
	metrics      Metrics
}

// StreamEvent is emitted as NDJSON on stdout when Config.JSONStream is true.
type StreamEvent struct {
	Type          string           `json:"type"`
	Timestamp     string           `json:"ts"`
	Version       string           `json:"version,omitempty"`
	StartURL      string           `json:"start_url,omitempty"`
	OutputDir     string           `json:"output_dir,omitempty"`
	MaxDepth      int              `json:"max_depth,omitempty"`
	CrawlWorkers  int              `json:"crawl_workers,omitempty"`
	MaxDLWorkers  int              `json:"max_dl_workers,omitempty"`
	BloomCap      uint64           `json:"bloom_cap,omitempty"`
	BloomBytes    uint64           `json:"bloom_bytes,omitempty"`
	Interfaces    []NICStatusEvent `json:"interfaces,omitempty"`
	Status        *StatusSnapshot  `json:"status,omitempty"`
	File          string           `json:"file,omitempty"`
	URL           string           `json:"url,omitempty"`
	Bytes         int64            `json:"bytes,omitempty"`
	Delta         int              `json:"delta,omitempty"`
	ActiveWorkers int64            `json:"active_workers,omitempty"`
	Utilization   float64          `json:"utilization,omitempty"`
	Message       string           `json:"message,omitempty"`
}

// NICStatusEvent reports per-interface metadata and queue fill level.
type NICStatusEvent struct {
	Name   string `json:"name"`
	IP     string `json:"ip"`
	Speed  string `json:"speed"`
	Queued int    `json:"queued"`
	Cap    int    `json:"cap"`
}

// StatusSnapshot holds a point-in-time telemetry snapshot for NDJSON streaming.
type StatusSnapshot struct {
	Paused          bool             `json:"paused"`
	ElapsedMs       int64            `json:"elapsed_ms"`
	PagesCrawled    int64            `json:"pages_crawled"`
	LinksDiscovered int64            `json:"links_discovered"`
	CrawlQueue      int              `json:"crawl_queue"`
	CrawlQueueCap   int              `json:"crawl_queue_cap"`
	DLQueue         int              `json:"dl_queue"`
	DLQueueCap      int              `json:"dl_queue_cap"`
	PriorityQueue   int              `json:"priority_queue"`
	DLSuccess       int64            `json:"dl_success"`
	DLDuplicates    int64            `json:"dl_duplicates"`
	DLInvalid       int64            `json:"dl_invalid"`
	DLFailed        int64            `json:"dl_failed"`
	DLRetries       int64            `json:"dl_retries"`
	HTTPErrors      int64            `json:"http_errors"`
	BytesDownloaded int64            `json:"bytes_downloaded"`
	Mbps            float64          `json:"mbps"`
	PagesPerSec     float64          `json:"pages_per_sec"`
	ActiveDLWorkers int64            `json:"active_dl_workers"`
	PeakDLWorkers   int64            `json:"peak_dl_workers"`
	Goroutines      int              `json:"goroutines"`
	PeakGoroutines  int64            `json:"peak_goroutines"`
	AllocBytes      uint64           `json:"alloc_bytes"`
	FastPages       uint64           `json:"fast_pages"`
	FastAvgUs       uint64           `json:"fast_avg_us"`
	SlowPages       uint64           `json:"slow_pages"`
	SlowAvgUs       uint64           `json:"slow_avg_us"`
	FastPercent     float64          `json:"fast_percent"`
	HLLEstimate     uint64           `json:"hll_estimate"`
	BloomCount      uint64           `json:"bloom_count"`
	DroppedPages    int64            `json:"dropped_pages"`
	DroppedDLs      int64            `json:"dropped_dls"`
	NICQueues       []NICStatusEvent `json:"nic_queues"`
}

// NewSpidex constructs and validates a new Spidex crawler instance.
func NewSpidex(cfg Config) (*Spidex, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	parsed, err := url.Parse(cfg.StartURL)
	if err != nil {
		return nil, err
	}
	rootHost := strings.ToLower(parsed.Hostname())
	rootHost = strings.TrimPrefix(rootHost, "www.")

	var excludeRe *regexp.Regexp
	if cfg.ExcludePattern != "" {
		excludeRe, err = regexp.Compile(cfg.ExcludePattern)
		if err != nil {
			return nil, fmt.Errorf("invalid exclude pattern %q: %w", cfg.ExcludePattern, err)
		}
	}

	netMgr := NewNetworkManager(cfg)
	ifaceCount := netMgr.InterfaceCount()
	dlQueues := make([]chan downloadTask, ifaceCount)
	perIfaceCap := cfg.QueueSize / ifaceCount
	if perIfaceCap < 64 {
		perIfaceCap = 64
	}
	for i := range dlQueues {
		dlQueues[i] = make(chan downloadTask, perIfaceCap)
	}

	ctx, cancel := context.WithCancel(context.Background())

	s := &Spidex{
		cfg:           cfg,
		baseURL:       parsed,
		rootHost:      rootHost,
		excludeRe:     excludeRe,
		netMgr:        netMgr,
		limiter:       NewTokenBucket(cfg.RequestsPerSec, max(4, cfg.CrawlWorkers+cfg.InitialDLWorkers)),
		tokenizer:     NewTokenizerCoordinator(cfg.FastPathMaxBytes, cfg.SlowPathMinBytes),
		bloom:         NewBloomFilter(cfg.BloomCapacity, cfg.BloomHashCount),
		hll:           NewHyperLogLog14(),
		robots:        newRobotsCache(),
		dlPending:     make(map[string]bool),
		dlDone:        make(map[string]bool),
		fileHashes:    make(map[string]string),
		crawlQueue:    make(chan crawlTask, cfg.QueueSize),
		dlQueues:      dlQueues,
		priorityQueue: make(chan downloadTask, max(256, cfg.QueueSize/4)),
		ctx:           ctx,
		cancel:        cancel,
		copyBufPool: sync.Pool{
			New: func() any {
				buf := make([]byte, cfg.CopyBufferBytes)
				return &buf
			},
		},
		eventOut:  os.Stdout,
		controlIn: os.Stdin,
		metrics:   Metrics{StartTime: time.Now()},
	}

	return s, nil
}

// emitEvent writes a single NDJSON line when JSONStream mode is active.
func (s *Spidex) emitEvent(ev StreamEvent) {
	if !s.cfg.JSONStream || s.eventOut == nil {
		return
	}
	ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	s.eventMu.Lock()
	_, _ = s.eventOut.Write(append(data, '\n'))
	s.eventMu.Unlock()
}

// snapshotStatus builds a point-in-time telemetry snapshot.
func (s *Spidex) snapshotStatus() StatusSnapshot {
	dlQueued, dlCap := s.totalDownloadQueueStatus()
	elapsed := time.Since(s.metrics.StartTime)
	sec := elapsed.Seconds()
	pages := s.metrics.PagesCrawled.Load()
	bytesDL := s.metrics.BytesDownloaded.Load()
	var mbps, pps float64
	if sec > 0 {
		mbps = float64(bytesDL) * 8 / sec / 1024 / 1024
		pps = float64(pages) / sec
	}
	tStats := s.tokenizer.Stats()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	ifaces := s.netMgr.Interfaces()
	nicQueues := make([]NICStatusEvent, len(ifaces))
	for i, nic := range ifaces {
		qLen, qCap := 0, 0
		if i < len(s.dlQueues) {
			qLen = len(s.dlQueues[i])
			qCap = cap(s.dlQueues[i])
		}
		nicQueues[i] = NICStatusEvent{
			Name:   nic.Name,
			IP:     nic.IP,
			Speed:  nic.Speed,
			Queued: qLen,
			Cap:    qCap,
		}
	}

	return StatusSnapshot{
		Paused:          s.paused.Load(),
		ElapsedMs:       elapsed.Milliseconds(),
		PagesCrawled:    pages,
		LinksDiscovered: s.metrics.LinksDiscovered.Load(),
		CrawlQueue:      len(s.crawlQueue),
		CrawlQueueCap:   cap(s.crawlQueue),
		DLQueue:         dlQueued,
		DLQueueCap:      dlCap,
		PriorityQueue:   len(s.priorityQueue),
		DLSuccess:       s.metrics.DLSuccess.Load(),
		DLDuplicates:    s.metrics.DLDuplicates.Load(),
		DLInvalid:       s.metrics.DLInvalid.Load(),
		DLFailed:        s.metrics.DLFailed.Load(),
		DLRetries:       s.metrics.DLRetries.Load(),
		HTTPErrors:      s.metrics.HTTPErrors.Load(),
		BytesDownloaded: bytesDL,
		Mbps:            mbps,
		PagesPerSec:     pps,
		ActiveDLWorkers: s.metrics.ActiveDLWorkers.Load(),
		PeakDLWorkers:   s.metrics.PeakDLWorkers.Load(),
		Goroutines:      runtime.NumGoroutine(),
		PeakGoroutines:  s.metrics.PeakGoroutines.Load(),
		AllocBytes:      mem.Alloc,
		FastPages:       tStats.FastPages,
		FastAvgUs:       tStats.FastAvgUs,
		SlowPages:       tStats.SlowPages,
		SlowAvgUs:       tStats.SlowAvgUs,
		FastPercent:     tStats.FastPercent,
		HLLEstimate:     s.hll.Estimate(),
		BloomCount:      s.bloom.Count(),
		DroppedPages:    s.metrics.DroppedPages.Load(),
		DroppedDLs:      s.metrics.DroppedDLs.Load(),
		NICQueues:       nicQueues,
	}
}

// waitIfPaused blocks while the crawler is paused, waking immediately on cancel or resume.
func (s *Spidex) waitIfPaused() bool {
	for s.paused.Load() {
		if !s.sleepWithContext(s.ctx, 100*time.Millisecond) {
			return false
		}
	}
	return s.ctx.Err() == nil
}

// handleControlCommand processes a single control line (pause, resume, scale +N, stop).
func (s *Spidex) handleControlCommand(line string) {
	cmd := strings.TrimSpace(line)
	if cmd == "" {
		return
	}
	fields := strings.Fields(cmd)
	switch strings.ToLower(fields[0]) {
	case "pause":
		s.paused.Store(true)
		s.emitEvent(StreamEvent{Type: "control", Message: "paused"})
	case "resume":
		s.paused.Store(false)
		s.emitEvent(StreamEvent{Type: "control", Message: "resumed"})
	case "scale":
		delta := 4
		if len(fields) > 1 {
			if n, err := strconv.Atoi(strings.TrimPrefix(fields[1], "+")); err == nil && n > 0 {
				delta = n
			}
		}
		added := s.spawnDownloadWorkers(delta)
		s.emitEvent(StreamEvent{
			Type:          "scale",
			Delta:         added,
			ActiveWorkers: s.metrics.ActiveDLWorkers.Load(),
			Message:       fmt.Sprintf("manual scale +%d", added),
		})
	case "stop", "quit":
		s.emitEvent(StreamEvent{Type: "control", Message: "stopping"})
		s.Stop()
	}
}

func (s *Spidex) controlListener() {
	if s.controlIn == nil {
		return
	}
	scanner := bufio.NewScanner(s.controlIn)
	for scanner.Scan() {
		if s.ctx.Err() != nil {
			return
		}
		s.handleControlCommand(scanner.Text())
	}
}

// Stop initiates an idempotent graceful shutdown.
func (s *Spidex) Stop() {
	s.shutdownOnce.Do(func() {
		s.cancel()
	})
}

// Close releases file handles and idle network connections.
func (s *Spidex) Close() {
	s.Stop()
	if s.visitedLog != nil {
		_ = s.visitedLog.Close()
	}
	if s.downloadLog != nil {
		_ = s.downloadLog.Close()
	}
	if s.netMgr != nil {
		s.netMgr.CloseIdleConnections()
	}
}

// MetricsSnapshot returns current counters and tokenizer stats.
func (s *Spidex) Stats() (pages, links, dlSuccess, dlDuplicates, dlFailed, bytesDownloaded int64) {
	return s.metrics.PagesCrawled.Load(),
		s.metrics.LinksDiscovered.Load(),
		s.metrics.DLSuccess.Load(),
		s.metrics.DLDuplicates.Load(),
		s.metrics.DLFailed.Load(),
		s.metrics.BytesDownloaded.Load()
}

// Run executes the crawl and download pipeline until completion or cancellation.
func (s *Spidex) Run() error {
	if err := os.MkdirAll(s.cfg.OutputDir, 0755); err != nil {
		return fmt.Errorf("create output dir %s: %w", s.cfg.OutputDir, err)
	}

	if s.cfg.EnableLogs {
		ts := time.Now().Format("20060102_150405")
		var err error
		s.visitedLog, err = NewBufferedLog(filepath.Join(s.cfg.LogDir, fmt.Sprintf("visited_%s.txt", ts)))
		if err != nil {
			return fmt.Errorf("open visited log: %w", err)
		}
		s.downloadLog, err = NewBufferedLog(filepath.Join(s.cfg.LogDir, fmt.Sprintf("downloads_%s.txt", ts)))
		if err != nil {
			return fmt.Errorf("open download log: %w", err)
		}
	}

	// Signal handler for Ctrl-C / SIGTERM without goroutine leak.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	s.bgWg.Add(1)
	go func() {
		defer s.bgWg.Done()
		select {
		case sig := <-sigChan:
			if !s.cfg.JSONStream {
				fmt.Printf("\n[!] Received %v — initiating graceful shutdown...\n", sig)
			} else {
				s.emitEvent(StreamEvent{Type: "control", Message: fmt.Sprintf("signal %v", sig)})
			}
			s.Stop()
		case <-s.ctx.Done():
		}
	}()

	// Listen for interactive control commands over stdin when streaming NDJSON to a TUI.
	if s.cfg.JSONStream {
		go s.controlListener()
	}

	// Start background monitors (auto-scaler, goroutine watchdog, status reporter).
	s.bgWg.Add(3)
	go s.autoScaler()
	go s.goroutineWatchdog()
	go s.statusReporter()

	// Seed the starting URL before launching workers.
	s.enqueueCrawl(s.cfg.StartURL, 0)

	// Start crawl workers.
	for i := 0; i < s.cfg.CrawlWorkers; i++ {
		s.workersWg.Add(1)
		go s.crawlWorker()
	}

	// Start initial download workers distributed across interfaces.
	s.spawnDownloadWorkers(s.cfg.InitialDLWorkers)

	// Wait for all crawled pages AND all queued downloads (including retries) to finish.
	doneAll := make(chan struct{})
	go func() {
		s.crawlWorkWg.Wait()
		s.dlWorkWg.Wait()
		close(doneAll)
	}()

	select {
	case <-doneAll:
	case <-s.ctx.Done():
	}

	// Signal workers and background monitors to stop, then wait cleanly.
	s.Stop()
	s.workersWg.Wait()
	s.bgWg.Wait()

	return nil
}

func (s *Spidex) spawnDownloadWorkers(count int) int {
	started := 0
	ifaceCount := s.netMgr.InterfaceCount()
	for i := 0; i < count; i++ {
		if runtime.NumGoroutine() >= s.cfg.MaxGoroutines {
			break
		}
		cur := s.metrics.ActiveDLWorkers.Add(1)
		if int(cur) > s.cfg.MaxDLWorkers {
			s.metrics.ActiveDLWorkers.Add(-1)
			break
		}
		updatePeak(&s.metrics.PeakDLWorkers, cur)
		ifaceID := i % ifaceCount
		slot := i / ifaceCount
		s.workersWg.Add(1)
		go s.downloadWorker(ifaceID, slot)
		started++
	}
	return started
}

func (s *Spidex) isInScope(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	if s.excludeRe != nil && s.excludeRe.MatchString(rawURL) {
		return false
	}
	if !s.cfg.SameDomain {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if host == s.rootHost || host == "www."+s.rootHost {
		return true
	}
	if s.cfg.AllowSubdomains && strings.HasSuffix(host, "."+s.rootHost) {
		return true
	}
	return false
}

// enqueueCrawl deduplicates via Bloom filter and schedules a page without deadlocking.
func (s *Spidex) enqueueCrawl(rawURL string, depth int) bool {
	if s.ctx.Err() != nil {
		return false
	}
	if s.cfg.MaxDepth >= 0 && depth > s.cfg.MaxDepth {
		return false
	}
	norm := normalizeForDedup(rawURL)
	if norm == "" {
		return false
	}
	if s.bloom.TestAndAdd([]byte(norm)) {
		return false
	}
	s.hll.Insert([]byte(norm))
	s.metrics.LinksDiscovered.Add(1)
	if s.visitedLog != nil {
		s.visitedLog.WriteLine(rawURL)
	}

	s.crawlWorkWg.Add(1)
	select {
	case s.crawlQueue <- crawlTask{URL: rawURL, Depth: depth}:
		return true
	case <-s.ctx.Done():
		s.crawlWorkWg.Done()
		return false
	default:
		s.crawlWorkWg.Done()
		s.metrics.DroppedPages.Add(1)
		return false
	}
}

// enqueueDownload atomically reserves a document URL and dispatches it across NIC queues.
func (s *Spidex) enqueueDownload(docURL string, depth int) bool {
	if s.ctx.Err() != nil {
		return false
	}
	s.dlStateMu.Lock()
	if s.dlDone[docURL] || s.dlPending[docURL] {
		s.dlStateMu.Unlock()
		return false
	}
	s.dlPending[docURL] = true
	s.dlStateMu.Unlock()

	ifaceID := int(s.nextIfaceIdx.Add(1)-1) % len(s.dlQueues)
	task := downloadTask{URL: docURL, Depth: depth, InterfaceID: ifaceID}

	s.dlWorkWg.Add(1)
	select {
	case s.dlQueues[ifaceID] <- task:
		return true
	default:
		select {
		case s.priorityQueue <- task:
			return true
		case <-s.ctx.Done():
			s.clearPendingDL(docURL)
			s.dlWorkWg.Done()
			return false
		default:
			s.clearPendingDL(docURL)
			s.dlWorkWg.Done()
			s.metrics.DroppedDLs.Add(1)
			return false
		}
	}
}

func (s *Spidex) clearPendingDL(docURL string) {
	s.dlStateMu.Lock()
	delete(s.dlPending, docURL)
	s.dlStateMu.Unlock()
}

func (s *Spidex) markCompleteDL(docURL string) {
	s.dlStateMu.Lock()
	delete(s.dlPending, docURL)
	s.dlDone[docURL] = true
	s.dlStateMu.Unlock()
	if s.downloadLog != nil {
		s.downloadLog.WriteLine(docURL)
	}
}

func (s *Spidex) crawlWorker() {
	defer s.workersWg.Done()

	drain := func() {
		for {
			select {
			case <-s.crawlQueue:
				s.crawlWorkWg.Done()
			default:
				return
			}
		}
	}

	for {
		if s.ctx.Err() != nil {
			drain()
			return
		}
		select {
		case <-s.ctx.Done():
			drain()
			return
		case task := <-s.crawlQueue:
			if !s.waitIfPaused() {
				s.crawlWorkWg.Done()
				drain()
				return
			}
			s.processPage(task)
			s.crawlWorkWg.Done()
		}
	}
}

func (s *Spidex) processPage(task crawlTask) {
	client := s.netMgr.NextClient()

	parsed, err := url.Parse(task.URL)
	if err != nil {
		return
	}
	if s.cfg.RespectRobots && !s.robots.IsAllowed(s.ctx, client, parsed, s.cfg.UserAgent) {
		return
	}

	// Politeness delay + jitter
	if delay := s.politenessDelay(); delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-s.ctx.Done():
			t.Stop()
			return
		}
	}

	reqCtx, cancel := context.WithTimeout(s.ctx, s.cfg.RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, task.URL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", s.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/pdf;q=0.9,*/*;q=0.8")

	resp, err := s.doRequestWithRetry(client, req)
	if err != nil {
		s.metrics.HTTPErrors.Add(1)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		s.metrics.HTTPErrors.Add(1)
		return
	}

	// Direct PDF/document response encountered during crawling: save immediately!
	if headerSaysPDF(resp.Header) {
		s.saveResponseAsDocument(task.URL, resp)
		return
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxHTMLBytes))
	if err != nil {
		return
	}

	// Check for PDF magic bytes even if Content-Type was missing/wrong.
	if hasPDFMagicBytes(body) && !isLikelyHTML(body) {
		s.saveBytesAsDocument(task.URL, resp.Header, body)
		return
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if ct != "" && !strings.Contains(ct, "html") && !strings.Contains(ct, "xml") && !isLikelyHTML(body) {
		return
	}

	s.metrics.PagesCrawled.Add(1)

	res := s.tokenizer.Process(body, resp.Request.URL, s.cfg.Extensions)

	// Queue discovered documents directly.
	for _, docURL := range res.DocumentURLs {
		if s.excludeRe != nil && s.excludeRe.MatchString(docURL) {
			continue
		}
		s.enqueueDownload(docURL, task.Depth)
	}

	// Queue discovered pages (or probe ambiguous links with HEAD if enabled).
	for _, nextURL := range res.URLs {
		if s.ctx.Err() != nil {
			return
		}
		if s.cfg.ProbeHead && s.probeIsPDF(client, nextURL) {
			s.enqueueDownload(nextURL, task.Depth)
			continue
		}
		if !s.isInScope(nextURL) {
			continue
		}
		if s.cfg.MaxDepth >= 0 && task.Depth >= s.cfg.MaxDepth {
			continue
		}
		if runtime.NumGoroutine() > s.cfg.MaxGoroutines/2 {
			continue
		}
		s.enqueueCrawl(nextURL, task.Depth+1)
	}
}

func (s *Spidex) probeIsPDF(client *http.Client, targetURL string) bool {
	if cached, ok := s.headCache.Load(targetURL); ok {
		return cached.(bool)
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.cfg.HeadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", s.cfg.UserAgent)
	resp, err := s.doRequestWithRetry(client, req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	isPDF := headerSaysPDF(resp.Header) || strings.HasSuffix(strings.ToLower(extractDispositionFilename(resp.Header)), ".pdf")
	s.headCache.Store(targetURL, isPDF)
	return isPDF
}

func (s *Spidex) doRequestWithRetry(client *http.Client, req *http.Request) (*http.Response, error) {
	var resp *http.Response
	var err error
	for attempt := 0; attempt <= s.cfg.MaxRetries; attempt++ {
		if err := s.limiter.Wait(req.Context()); err != nil {
			return nil, err
		}
		resp, err = client.Do(req)
		if err != nil {
			if attempt == s.cfg.MaxRetries || req.Context().Err() != nil {
				return nil, err
			}
			if !s.sleepWithContext(req.Context(), s.cfg.RetryBackoff*time.Duration(1<<attempt)) {
				return nil, req.Context().Err()
			}
			req = req.Clone(req.Context())
			continue
		}

		// Retry on 429 Too Many Requests or transient 5xx.
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return resp, nil
		}
		if attempt == s.cfg.MaxRetries {
			return resp, nil
		}

		delay := s.retryDelayFromHeader(resp.Header.Get("Retry-After"), attempt)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		s.metrics.HTTPErrors.Add(1)

		if !s.sleepWithContext(req.Context(), delay) {
			return nil, req.Context().Err()
		}
		req = req.Clone(req.Context())
	}
	return resp, err
}

func (s *Spidex) retryDelayFromHeader(retryAfter string, attempt int) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > s.cfg.MaxRetryAfter {
			return s.cfg.MaxRetryAfter
		}
		return d
	}
	d := s.cfg.RetryBackoff * time.Duration(1<<attempt)
	if d > s.cfg.MaxRetryAfter {
		return s.cfg.MaxRetryAfter
	}
	return d
}

func (s *Spidex) sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Spidex) politenessDelay() time.Duration {
	d := s.cfg.PoliteDelay
	if s.cfg.RandomJitter > 0 {
		d += time.Duration(rand.Int63n(int64(s.cfg.RandomJitter)))
	}
	return d
}

func (s *Spidex) downloadWorker(ifaceID, slot int) {
	defer s.workersWg.Done()
	defer s.metrics.ActiveDLWorkers.Add(-1)

	client := s.netMgr.ClientForInterface(ifaceID, slot)
	myQueue := s.dlQueues[ifaceID%len(s.dlQueues)]

	for {
		var task downloadTask
		// Check priority queue first without blocking, then wait cleanly.
		select {
		case task = <-s.priorityQueue:
		default:
			select {
			case task = <-s.priorityQueue:
			case task = <-myQueue:
			case <-s.ctx.Done():
				return
			}
		}

		if !s.waitIfPaused() {
			s.clearPendingDL(task.URL)
			s.dlWorkWg.Done()
			return
		}

		s.metrics.DLAttempts.Add(1)
		written, err := s.downloadDocument(client, task)
		switch {
		case err == nil:
			s.metrics.DLSuccess.Add(1)
			s.metrics.BytesDownloaded.Add(written)
			s.markCompleteDL(task.URL)
			s.dlWorkWg.Done()
		case errors.Is(err, ErrDuplicateFile):
			s.metrics.DLDuplicates.Add(1)
			s.emitEvent(StreamEvent{Type: "duplicate", URL: task.URL})
			s.markCompleteDL(task.URL)
			s.dlWorkWg.Done()
		case errors.Is(err, ErrInvalidPDF):
			s.metrics.DLInvalid.Add(1)
			s.emitEvent(StreamEvent{Type: "invalid", URL: task.URL})
			s.clearPendingDL(task.URL)
			s.dlWorkWg.Done()
		default:
			if task.Retry < s.cfg.MaxRetries && s.ctx.Err() == nil {
				task.Retry++
				s.metrics.DLRetries.Add(1)
				s.requeueRetry(task)
			} else {
				s.metrics.DLFailed.Add(1)
				s.clearPendingDL(task.URL)
				s.dlWorkWg.Done()
			}
		}
	}
}

// requeueRetry schedules a delayed retry while holding the task's dlWorkWg count.
func (s *Spidex) requeueRetry(task downloadTask) {
	go func() {
		delay := s.cfg.RetryBackoff * time.Duration(1<<(task.Retry-1))
		if !s.sleepWithContext(s.ctx, delay) {
			s.clearPendingDL(task.URL)
			s.dlWorkWg.Done()
			return
		}
		select {
		case s.priorityQueue <- task:
			// Ownership of dlWorkWg count transfers to the worker that pops task.
		case <-s.ctx.Done():
			s.clearPendingDL(task.URL)
			s.dlWorkWg.Done()
		default:
			s.metrics.DLFailed.Add(1)
			s.clearPendingDL(task.URL)
			s.dlWorkWg.Done()
		}
	}()
}

// downloadDocument streams a document into a temp file, hashes it in a single
// pass (SHA-256), validates PDF structure if required, deduplicates by content,
// and atomically renames into OutputDir.
func (s *Spidex) downloadDocument(client *http.Client, task downloadTask) (int64, error) {
	reqCtx, cancel := context.WithTimeout(s.ctx, s.cfg.DownloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, task.URL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", s.cfg.UserAgent)
	req.Header.Set("Accept", "*/*")

	resp, err := s.doRequestWithRetry(client, req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	return s.streamAndFinalize(task.URL, resp.Header, resp.ContentLength, resp.Body)
}

func (s *Spidex) saveResponseAsDocument(docURL string, resp *http.Response) {
	s.dlStateMu.Lock()
	if s.dlDone[docURL] || s.dlPending[docURL] {
		s.dlStateMu.Unlock()
		return
	}
	s.dlPending[docURL] = true
	s.dlStateMu.Unlock()

	s.metrics.DLAttempts.Add(1)
	written, err := s.streamAndFinalize(docURL, resp.Header, resp.ContentLength, resp.Body)
	switch {
	case err == nil:
		s.metrics.DLSuccess.Add(1)
		s.metrics.BytesDownloaded.Add(written)
		s.markCompleteDL(docURL)
	case errors.Is(err, ErrDuplicateFile):
		s.metrics.DLDuplicates.Add(1)
		s.markCompleteDL(docURL)
	case errors.Is(err, ErrInvalidPDF):
		s.metrics.DLInvalid.Add(1)
		s.clearPendingDL(docURL)
	default:
		s.metrics.DLFailed.Add(1)
		s.clearPendingDL(docURL)
	}
}

func (s *Spidex) saveBytesAsDocument(docURL string, header http.Header, body []byte) {
	s.dlStateMu.Lock()
	if s.dlDone[docURL] || s.dlPending[docURL] {
		s.dlStateMu.Unlock()
		return
	}
	s.dlPending[docURL] = true
	s.dlStateMu.Unlock()

	s.metrics.DLAttempts.Add(1)
	written, err := s.streamAndFinalize(docURL, header, int64(len(body)), bytes.NewReader(body))
	switch {
	case err == nil:
		s.metrics.DLSuccess.Add(1)
		s.metrics.BytesDownloaded.Add(written)
		s.markCompleteDL(docURL)
	case errors.Is(err, ErrDuplicateFile):
		s.metrics.DLDuplicates.Add(1)
		s.markCompleteDL(docURL)
	default:
		s.metrics.DLInvalid.Add(1)
		s.clearPendingDL(docURL)
	}
}

func (s *Spidex) streamAndFinalize(docURL string, header http.Header, expectedLen int64, body io.Reader) (int64, error) {
	tmpFile, err := os.CreateTemp(s.cfg.OutputDir, ".spidex-*.tmp")
	if err != nil {
		return 0, err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	reader := bufio.NewReaderSize(io.LimitReader(body, s.cfg.MaxDocBytes+1), 32*1024)
	head, peekErr := reader.Peek(512)
	if len(head) == 0 && peekErr != nil && peekErr != io.EOF {
		_ = tmpFile.Close()
		return 0, peekErr
	}

	isPDFTarget := strings.HasSuffix(strings.ToLower(pickDownloadFilename(docURL, header)), ".pdf") || headerSaysPDF(header)
	if s.cfg.StrictPDF && isPDFTarget {
		if isLikelyHTML(head) && !hasPDFMagicBytes(head) {
			_ = tmpFile.Close()
			return 0, ErrInvalidPDF
		}
		if !hasPDFMagicBytes(head) {
			_ = tmpFile.Close()
			return 0, ErrInvalidPDF
		}
	}

	hasher := sha256.New()
	bufPtr := s.copyBufPool.Get().(*[]byte)
	written, copyErr := io.CopyBuffer(io.MultiWriter(tmpFile, hasher), reader, *bufPtr)
	s.copyBufPool.Put(bufPtr)

	if copyErr != nil {
		_ = tmpFile.Close()
		return 0, copyErr
	}
	if written == 0 || written > s.cfg.MaxDocBytes {
		_ = tmpFile.Close()
		return 0, ErrInvalidPDF
	}
	if expectedLen > 0 && written != expectedLen {
		_ = tmpFile.Close()
		return 0, ErrSizeMismatch
	}
	if err := tmpFile.Close(); err != nil {
		return 0, err
	}

	digest := hex.EncodeToString(hasher.Sum(nil))
	filename := pickDownloadFilename(docURL, header)

	if s.cfg.DedupByHash {
		s.dlStateMu.Lock()
		if existing, exists := s.fileHashes[digest]; exists {
			s.dlStateMu.Unlock()
			return 0, fmt.Errorf("duplicate of %s: %w", existing, ErrDuplicateFile)
		}
		s.fileHashes[digest] = filename
		s.dlStateMu.Unlock()
	}

	destPath, err := s.allocateAndMove(tmpPath, filename)
	if err != nil {
		if s.cfg.DedupByHash {
			s.dlStateMu.Lock()
			delete(s.fileHashes, digest)
			s.dlStateMu.Unlock()
		}
		return 0, err
	}
	cleanupTmp = false

	if s.cfg.JSONStream {
		s.emitEvent(StreamEvent{
			Type:  "download",
			File:  filepath.Base(destPath),
			URL:   docURL,
			Bytes: written,
		})
	} else if s.cfg.Verbose {
		fmt.Printf("[+] Saved %s (%s)\n", filepath.Base(destPath), formatBytes(written))
	}
	return written, nil
}

// allocateAndMove atomically reserves a non-colliding filename and moves tmpPath into place.
func (s *Spidex) allocateAndMove(tmpPath, filename string) (string, error) {
	s.fileCreateMu.Lock()
	defer s.fileCreateMu.Unlock()

	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	candidate := filepath.Join(s.cfg.OutputDir, filename)

	for i := 1; i <= 10000; i++ {
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			if err := os.Rename(tmpPath, candidate); err != nil {
				return "", err
			}
			return candidate, nil
		}
		candidate = filepath.Join(s.cfg.OutputDir, fmt.Sprintf("%s_%d%s", base, i, ext))
	}
	candidate = filepath.Join(s.cfg.OutputDir, fmt.Sprintf("%s_%d%s", base, time.Now().UnixNano(), ext))
	if err := os.Rename(tmpPath, candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

// =============================================================================
// 10. AUTO-SCALER, GOROUTINE WATCHDOG & TELEMETRY REPORTER
// =============================================================================

func (s *Spidex) totalDownloadQueueStatus() (queued, capacity int) {
	queued = len(s.priorityQueue)
	capacity = cap(s.priorityQueue)
	for _, q := range s.dlQueues {
		queued += len(q)
		capacity += cap(q)
	}
	return
}

func (s *Spidex) autoScaler() {
	defer s.bgWg.Done()
	ticker := time.NewTicker(s.cfg.ScaleInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			queued, capacity := s.totalDownloadQueueStatus()
			if capacity <= 0 {
				continue
			}
			util := float64(queued) / float64(capacity)
			curWorkers := int(s.metrics.ActiveDLWorkers.Load())
			numG := runtime.NumGoroutine()
			updatePeak(&s.metrics.PeakGoroutines, int64(numG))

			if util >= s.cfg.ScaleThreshold && curWorkers < s.cfg.MaxDLWorkers && numG < s.cfg.MaxGoroutines/2 {
				add := 4
				if util > 0.9 {
					add = 8
				}
				if added := s.spawnDownloadWorkers(add); added > 0 {
					if s.cfg.JSONStream {
						s.emitEvent(StreamEvent{
							Type:          "scale",
							Delta:         added,
							ActiveWorkers: int64(curWorkers + added),
							Utilization:   util * 100,
						})
					} else if s.cfg.Verbose {
						fmt.Printf("[*] Auto-scaled +%d download workers (now %d, util %.1f%%)\n",
							added, curWorkers+added, util*100)
					}
				}
			}
		}
	}
}

func (s *Spidex) goroutineWatchdog() {
	defer s.bgWg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	consecutiveHigh := 0
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			n := runtime.NumGoroutine()
			updatePeak(&s.metrics.PeakGoroutines, int64(n))

			if n > s.cfg.MaxGoroutines*2 {
				fmt.Printf("\n[!] WATCHDOG EMERGENCY STOP: %d goroutines (limit %d)\n", n, s.cfg.MaxGoroutines)
				s.Stop()
				return
			}
			if n > s.cfg.MaxGoroutines {
				consecutiveHigh++
				runtime.GC()
				if consecutiveHigh >= 5 {
					fmt.Printf("\n[!] WATCHDOG STOP: sustained high goroutines (%d)\n", n)
					s.Stop()
					return
				}
			} else {
				consecutiveHigh = 0
			}
		}
	}
}

func (s *Spidex) statusReporter() {
	defer s.bgWg.Done()
	ticker := time.NewTicker(s.cfg.StatusInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			snap := s.snapshotStatus()
			if s.cfg.JSONStream {
				s.emitEvent(StreamEvent{Type: "status", Status: &snap})
				continue
			}
			fmt.Printf("[STATUS] Pages:%d | CrawlQ:%d | DL:%d (Dup:%d Fail:%d Q:%d W:%d) | %.2f Mbps | Fast:%.0f%% | HLL:~%d | G:%d\n",
				snap.PagesCrawled,
				snap.CrawlQueue,
				snap.DLSuccess,
				snap.DLDuplicates,
				snap.DLFailed,
				snap.DLQueue,
				snap.ActiveDLWorkers,
				snap.Mbps,
				snap.FastPercent,
				snap.HLLEstimate,
				snap.Goroutines,
			)
		}
	}
}

// PrintBanner prints startup configuration summary (or emits NDJSON banner event).
func (s *Spidex) PrintBanner() {
	if s.cfg.JSONStream {
		ifaces := s.netMgr.Interfaces()
		nics := make([]NICStatusEvent, len(ifaces))
		for i, nic := range ifaces {
			nics[i] = NICStatusEvent{Name: nic.Name, IP: nic.IP, Speed: nic.Speed}
		}
		s.emitEvent(StreamEvent{
			Type:         "banner",
			Version:      Version,
			StartURL:     s.cfg.StartURL,
			OutputDir:    s.cfg.OutputDir,
			MaxDepth:     s.cfg.MaxDepth,
			CrawlWorkers: s.cfg.CrawlWorkers,
			MaxDLWorkers: s.cfg.MaxDLWorkers,
			BloomCap:     s.cfg.BloomCapacity,
			BloomBytes:   s.bloom.MemoryBytes(),
			Interfaces:   nics,
		})
		return
	}
	fmt.Printf("=================================================================\n")
	fmt.Printf(" SPIDEX v%s — Monolithic High-Throughput Go Web Crawler\n", Version)
	fmt.Printf("=================================================================\n")
	fmt.Printf(" Target URL     : %s\n", s.cfg.StartURL)
	fmt.Printf(" Output Dir     : %s\n", s.cfg.OutputDir)
	fmt.Printf(" Max Depth      : %d (-1 = unlimited)\n", s.cfg.MaxDepth)
	fmt.Printf(" Workers        : %d crawl | %d->%d download (auto-scale)\n",
		s.cfg.CrawlWorkers, s.cfg.InitialDLWorkers, s.cfg.MaxDLWorkers)
	fmt.Printf(" Rate Limit     : %.1f req/s (delay %v + jitter %v)\n",
		s.cfg.RequestsPerSec, s.cfg.PoliteDelay, s.cfg.RandomJitter)
	fmt.Printf(" Extensions     : %s (strict PDF: %v, SHA-256 dedup: %v)\n",
		strings.Join(s.cfg.Extensions, ", "), s.cfg.StrictPDF, s.cfg.DedupByHash)
	fmt.Printf(" Bloom Filter   : %d capacity (%s RAM) | HLL: 16 KB\n",
		s.cfg.BloomCapacity, formatBytes(int64(s.bloom.MemoryBytes())))
	fmt.Printf(" Network NICs   : %d active\n", s.netMgr.InterfaceCount())
	for _, nic := range s.netMgr.Interfaces() {
		fmt.Printf("   - %s (%s) [%s]\n", nic.Name, nic.IP, nic.Speed)
	}
	fmt.Printf("=================================================================\n\n")
}

// PrintSummary prints detailed final crawl, download, tokenizer, and resource statistics.
func (s *Spidex) PrintSummary() {
	if s.cfg.JSONStream {
		snap := s.snapshotStatus()
		s.emitEvent(StreamEvent{Type: "summary", Status: &snap})
		return
	}
	elapsed := time.Since(s.metrics.StartTime)
	pages := s.metrics.PagesCrawled.Load()
	links := s.metrics.LinksDiscovered.Load()
	dlOK := s.metrics.DLSuccess.Load()
	dlDup := s.metrics.DLDuplicates.Load()
	dlFail := s.metrics.DLFailed.Load()
	dlInv := s.metrics.DLInvalid.Load()
	dlBytes := s.metrics.BytesDownloaded.Load()
	tStats := s.tokenizer.Stats()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	fmt.Printf("\n======================= SPIDEX SUMMARY ==========================\n")
	fmt.Printf(" Duration         : %v\n", elapsed.Round(time.Millisecond))
	fmt.Printf(" Pages Crawled    : %d\n", pages)
	fmt.Printf(" Unique URLs      : %d (Bloom) | ~%d (HyperLogLog)\n", links, s.hll.Estimate())
	fmt.Printf(" Documents Saved  : %d (%s)\n", dlOK, formatBytes(dlBytes))
	fmt.Printf(" Deduplicated     : %d | Invalid: %d | Failed: %d | Retries: %d\n",
		dlDup, dlInv, dlFail, s.metrics.DLRetries.Load())
	if sec := elapsed.Seconds(); sec > 0 {
		fmt.Printf(" Throughput       : %.2f pages/s | %.2f docs/s | %.2f Mbps\n",
			float64(pages)/sec, float64(dlOK)/sec, float64(dlBytes)*8/sec/1024/1024)
	}
	fmt.Printf(" Two-Tier Parser  : Fast %d pages (avg %dµs, %.1f%%) | Slow %d pages (avg %dµs)\n",
		tStats.FastPages, tStats.FastAvgUs, tStats.FastPercent, tStats.SlowPages, tStats.SlowAvgUs)
	fmt.Printf(" Peak Resources   : %d DL workers | %d goroutines | Alloc %s\n",
		s.metrics.PeakDLWorkers.Load(), s.metrics.PeakGoroutines.Load(), formatBytes(int64(mem.Alloc)))
	if droppedP, droppedD := s.metrics.DroppedPages.Load(), s.metrics.DroppedDLs.Load(); droppedP > 0 || droppedD > 0 {
		fmt.Printf(" Queue Drops      : %d pages, %d downloads (increase -queue-size)\n", droppedP, droppedD)
	}
	fmt.Printf("=================================================================\n")
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// =============================================================================
// 11. CLI ENTRYPOINT
// =============================================================================

func main() {
	cfg := DefaultConfig()
	var extFlag string
	var nicFlag string
	var showVersion bool

	flag.StringVar(&cfg.StartURL, "url", "", "Starting URL to crawl (prompts interactively if omitted)")
	flag.StringVar(&cfg.OutputDir, "out", cfg.OutputDir, "Output directory for downloaded documents")
	flag.StringVar(&cfg.LogDir, "log-dir", cfg.LogDir, "Directory for visited/download log files")
	flag.IntVar(&cfg.MaxDepth, "depth", cfg.MaxDepth, "Maximum crawl depth (-1 for unlimited)")
	flag.IntVar(&cfg.CrawlWorkers, "crawl-workers", cfg.CrawlWorkers, "Concurrent HTML crawl workers")
	flag.IntVar(&cfg.InitialDLWorkers, "dl-workers", cfg.InitialDLWorkers, "Initial document download workers")
	flag.IntVar(&cfg.MaxDLWorkers, "max-dl-workers", cfg.MaxDLWorkers, "Maximum auto-scaled download workers")
	flag.IntVar(&cfg.QueueSize, "queue-size", cfg.QueueSize, "Bounded crawl and download queue size")
	flag.Float64Var(&cfg.RequestsPerSec, "rate", cfg.RequestsPerSec, "Global HTTP rate limit in req/sec (0 = unlimited)")
	flag.DurationVar(&cfg.PoliteDelay, "delay", cfg.PoliteDelay, "Base politeness delay per crawled page")
	flag.DurationVar(&cfg.RequestTimeout, "timeout", cfg.RequestTimeout, "Per-page HTTP request timeout")
	flag.DurationVar(&cfg.DownloadTimeout, "dl-timeout", cfg.DownloadTimeout, "Per-document download timeout")
	flag.IntVar(&cfg.MaxRetries, "retries", cfg.MaxRetries, "Max retries for 429/5xx/network errors")
	flag.StringVar(&extFlag, "ext", ".pdf", "Comma-separated document extensions to download")
	flag.BoolVar(&cfg.SameDomain, "same-domain", cfg.SameDomain, "Restrict crawling to the starting domain")
	flag.BoolVar(&cfg.AllowSubdomains, "subdomains", cfg.AllowSubdomains, "Allow subdomains when -same-domain is enabled")
	flag.StringVar(&cfg.ExcludePattern, "exclude", cfg.ExcludePattern, "Regex of URLs to skip")
	flag.BoolVar(&cfg.ProbeHead, "probe-head", cfg.ProbeHead, "Send cached HEAD requests to detect extensionless PDFs")
	flag.BoolVar(&cfg.StrictPDF, "strict-pdf", cfg.StrictPDF, "Validate %PDF- magic bytes and reject HTML error pages")
	flag.BoolVar(&cfg.DedupByHash, "dedup", cfg.DedupByHash, "Deduplicate downloaded documents by SHA-256 hash")
	flag.BoolVar(&cfg.RespectRobots, "robots", cfg.RespectRobots, "Respect robots.txt Disallow directives")
	flag.BoolVar(&cfg.InsecureTLS, "insecure", cfg.InsecureTLS, "Skip TLS certificate verification")
	flag.BoolVar(&cfg.MultiNIC, "multi-nic", cfg.MultiNIC, "Bind HTTP clients across all active physical network interfaces")
	flag.StringVar(&nicFlag, "nics", "", "Comma-separated NIC names to bind when -multi-nic is enabled")
	flag.Uint64Var(&cfg.BloomCapacity, "bloom-cap", cfg.BloomCapacity, "Expected URL capacity for the Bloom filter")
	flag.IntVar(&cfg.MaxGoroutines, "max-goroutines", cfg.MaxGoroutines, "Goroutine watchdog safety limit")
	flag.BoolVar(&cfg.EnableLogs, "logs", cfg.EnableLogs, "Write visited and download logs to -log-dir")
	flag.BoolVar(&cfg.Verbose, "v", cfg.Verbose, "Verbose download and scaling output")
	flag.BoolVar(&cfg.JSONStream, "json-stream", false, "Emit NDJSON telemetry/events on stdout and accept control commands on stdin (for Ratatui TUI)")
	flag.DurationVar(&cfg.StatusInterval, "status-interval", cfg.StatusInterval, "Telemetry status reporting interval")
	flag.BoolVar(&showVersion, "version", false, "Print version information and exit")
	flag.Parse()

	if cfg.JSONStream && cfg.StatusInterval == DefaultConfig().StatusInterval {
		cfg.StatusInterval = 250 * time.Millisecond
	}

	if showVersion {
		fmt.Printf("spidex %s (commit %s, built %s, %s)\n", Version, Commit, BuildDate, runtime.Version())
		return
	}

	cfg.Extensions = strings.Split(extFlag, ",")
	if nicFlag != "" {
		cfg.MultiNIC = true
		cfg.SelectedNICs = strings.Split(nicFlag, ",")
	}

	// Interactive prompt fallback when -url is not supplied.
	if cfg.StartURL == "" {
		reader := bufio.NewReader(os.Stdin)
		fmt.Print("Enter starting URL: ")
		rawURL, _ := reader.ReadString('\n')
		cfg.StartURL = strings.TrimSpace(rawURL)

		fmt.Printf("Enter output directory [%s]: ", cfg.OutputDir)
		rawDir, _ := reader.ReadString('\n')
		if d := strings.TrimSpace(rawDir); d != "" {
			cfg.OutputDir = d
		}
	}

	if cfg.GCPercent > 0 {
		debug.SetGCPercent(cfg.GCPercent)
	}

	crawler, err := NewSpidex(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer crawler.Close()

	crawler.PrintBanner()
	if err := crawler.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "crawl error: %v\n", err)
		os.Exit(1)
	}
	crawler.PrintSummary()
}
