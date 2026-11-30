<p align="center">
  <img src="docs/assets/logo.png" alt="SPIDEX — High-Throughput Monolithic Go Web Crawler" width="760">
</p>

<p align="center">
  <a href="https://github.com/danindiana/spidex-crawler/actions/workflows/ci.yml">
    <img src="https://github.com/danindiana/spidex-crawler/actions/workflows/ci.yml/badge.svg" alt="CI Status">
  </a>
  <a href="https://github.com/danindiana/spidex-crawler/releases">
    <img src="https://img.shields.io/github/v/release/danindiana/spidex-crawler?style=flat-square&color=00ADD8" alt="Latest Release">
  </a>
  <a href="https://go.dev/">
    <img src="https://img.shields.io/badge/Go-1.24%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.24+">
  </a>
  <a href="https://ratatui.rs/">
    <img src="https://img.shields.io/badge/TUI-Ratatui%20(Rust)-F59E0B?style=flat-square&logo=rust&logoColor=white" alt="Ratatui TUI">
  </a>
  <a href="https://github.com/danindiana/spidex-crawler">
    <img src="https://img.shields.io/badge/Core%20Dependencies-0%20External%20(Stdlib%20Only)-3FB950?style=flat-square" alt="Zero Dependencies">
  </a>
  <a href="LICENSE">
    <img src="https://img.shields.io/badge/License-MIT-F59E0B?style=flat-square" alt="MIT License">
  </a>
  <a href="https://github.com/danindiana/spidex-crawler">
    <img src="https://img.shields.io/badge/Platforms-Linux%20%7C%20macOS%20%7C%20Windows-58A6FF?style=flat-square" alt="Cross-Platform">
  </a>
</p>

---

**SPIDEX** is a high-throughput, **zero-dependency monolithic Go web crawler and document harvester** consolidated from multiple generations of experimental Go crawlers (`spidex`, `url_crawler` v1–v18, `ixgbe`, `multi_crawl`, `two-tier tokenizer`, and Bloom/HyperLogLog telemetry prototypes) into a single, rock-solid, race-tested `main.go` binary.

It combines **multi-NIC network interface binding**, **two-tier adaptive HTML tokenization**, **thread-safe Bloom filter deduplication**, **HyperLogLog cardinality estimation**, **single-pass SHA-256 content deduplication**, **multi-signal PDF validation**, **dynamic worker auto-scaling**, and a **goroutine watchdog** — using **only the Go standard library**.

---

## Table of Contents

- [Key Capabilities](#key-capabilities)
- [System Architecture](#system-architecture)
- [Two-Tier Adaptive HTML Tokenization](#two-tier-adaptive-html-tokenization)
- [Single-Pass Download & SHA-256 Deduplication Pipeline](#single-pass-download--sha-256-deduplication-pipeline)
- [Concurrency Model, Auto-Scaling & Graceful Shutdown](#concurrency-model-auto-scaling--graceful-shutdown)
- [Interactive Ratatui TUI (`spidex-tui`)](#interactive-ratatui-tui-spidex-tui)
- [Installation](#installation)
- [Quick Start & Usage Examples](#quick-start--usage-examples)
- [CLI Flag Reference](#cli-flag-reference)
- [Multi-NIC High-Throughput Tuning](#multi-nic-high-throughput-tuning)
- [Telemetry & Output Logs](#telemetry--output-logs)
- [Building, Testing & Regenerating Diagrams](#building-testing--regenerating-diagrams)
- [License](#license)

---

## Key Capabilities

| Subsystem | Design & Implementation | Why It Matters |
| --- | --- | --- |
| **Monolithic Stdlib Core** | Single [main.go](main.go) using only Go standard library packages | Instant reproducible builds, zero supply-chain bloat, cross-compiles cleanly to Linux/macOS/Windows |
| **Two-Tier Adaptive Tokenizer** | Routes small/index pages to a zero-DOM byte scanner (`<50 µs/page`) and large/repository pages to a structured multi-tag analyzer (`<a>`, `<area>`, `<embed>`, `<iframe>`, `<object>`, `<link>`, `<title>`) | High throughput on navigation-heavy indexes without missing embedded documents on research/library pages |
| **Probabilistic URL Frontier** | Built-in thread-safe **Bloom Filter** (double-hashing FNV-1a/FNV-1, ~10 bits/URL) + **14-bit HyperLogLog** (16 KB RAM, ~0.81% std error) | Deduplicates millions of URLs in a few megabytes of RAM instead of unbounded `map[string]bool` heap growth |
| **Multi-NIC Load Balancing** | Auto-detects active physical IPv4 interfaces, reads Linux `/sys/class/net/<if>/speed`, binds `net.Dialer.LocalAddr` per NIC, and dispatches via round-robin per-NIC queues | Saturates multi-interface / 10GbE servers without exhausting ephemeral ports on a single NIC |
| **Single-Pass Stream + SHA-256 Dedup** | Streams HTTP bodies into a temp file via `io.MultiWriter(tmpFile, sha256.New())` using `sync.Pool` (256 KB buffers), then atomically renames to a collision-safe filename | Eliminates multi-GB heap allocations, avoids re-reading files from disk to hash, and prevents partial or overwritten files |
| **Multi-Signal PDF Verification** | Validates `%PDF-` magic bytes, rejects disguised HTML error pages, checks `Content-Length`, decodes RFC 5987 `Content-Disposition` filenames, and supports optional cached `HEAD` probing | Guarantees saved PDFs are real documents rather than 200-OK login walls or HTML error pages |
| **Politeness & Resilience** | Context-aware token-bucket rate limiter, jittered politeness delay, `429 Retry-After` + exponential backoff retries for `5xx`/transient errors, host-anchored domain scoping, optional `robots.txt` cache | Polite by default, resilient against rate-limiting, and immune to accidental off-domain crawl escapes |
| **Auto-Scaler & Watchdog** | Scales download workers dynamically under queue pressure while enforcing `MaxGoroutines` limits, GC triggers, and idempotent `SIGINT`/`SIGTERM` cancellation | Never deadlocks on full queues, never leaks goroutines, and never panics on double-close or send-on-closed-channel |

---

## System Architecture

SPIDEX separates **page discovery** from **document downloading** using bounded, non-blocking queues, a probabilistic URL frontier, per-NIC HTTP client pools, and an independent control plane (auto-scaler, goroutine watchdog, and buffered telemetry logger).

<p align="center">
  <img src="docs/diagrams/architecture.svg" alt="SPIDEX System Architecture" width="100%">
</p>

> Diagram sources & raster exports: [`architecture.dot`](docs/diagrams/architecture.dot) · [`architecture.svg`](docs/diagrams/architecture.svg) · [`architecture.png`](docs/diagrams/architecture.png)

---

## Two-Tier Adaptive HTML Tokenization

Instead of paying full structured-parsing overhead on every navigation or directory index page, `TokenizerCoordinator.Decide()` inspects response size and URL structure to route each page between two specialized tiers:

1. **FastPath (Zero-DOM Byte Scanner)**: Scans raw bytes for whitespace-prefixed `href=` attributes (preventing `data-href=` false positives), skips non-HTTP schemes (`#`, `javascript:`, `mailto:`, `tel:`, `data:`), resolves relative URLs against `baseURL`, and separates document links from crawlable HTML links in tens of microseconds.
2. **SlowPath (Structured Multi-Tag Analyzer)**: Triggered for pages `>500 KB`, query-parameterized URLs, or document-repository paths (`/paper`, `/publication`, `/research`, `/document`, `/library`). Inspects `<a>`, `<area>`, `<embed>`, `<iframe>`, `<object>`, and document `<link>` elements while capturing `<title>` and link density.

<p align="center">
  <img src="docs/diagrams/two_tier_pipeline.svg" alt="Two-Tier Adaptive HTML Tokenization Pipeline" width="100%">
</p>

> Diagram sources & raster exports: [`two_tier_pipeline.dot`](docs/diagrams/two_tier_pipeline.dot) · [`two_tier_pipeline.svg`](docs/diagrams/two_tier_pipeline.svg) · [`two_tier_pipeline.png`](docs/diagrams/two_tier_pipeline.png)

---

## Single-Pass Download & SHA-256 Deduplication Pipeline

Every queued document traverses an isolated, collision-safe streaming pipeline designed for high concurrency:

1. **Atomic Reservation**: `enqueueDownload` checks and marks `dlPending`/`dlDone` under a single mutex before dispatching across per-NIC queues (falling back to the priority queue, never deadlocking).
2. **Header & Magic-Byte Preflight**: `bufio.Reader.Peek(512)` inspects the opening bytes before copying so disguised HTML error pages are rejected immediately when `-strict-pdf` is active.
3. **Single-Pass Disk Write + SHA-256**: `io.CopyBuffer` writes simultaneously to a private temp file (`.spidex-*.tmp`) and a `sha256.New()` hasher using a recycled 256 KB buffer from `sync.Pool`.
4. **Content Deduplication & Atomic Finalization**: If the SHA-256 digest matches a previously saved file, the temp file is discarded and counted under `DLDuplicates`. Otherwise, the filename is resolved from RFC 5987 `Content-Disposition` or the URL path, hardened against `../` path traversal, assigned a unique non-colliding path, and atomically moved via `os.Rename`.

<p align="center">
  <img src="docs/diagrams/download_dedup.svg" alt="Single-Pass Download and SHA-256 Deduplication Pipeline" width="100%">
</p>

> Diagram sources & raster exports: [`download_dedup.dot`](docs/diagrams/download_dedup.dot) · [`download_dedup.svg`](docs/diagrams/download_dedup.svg) · [`download_dedup.png`](docs/diagrams/download_dedup.png)

---

## Concurrency Model, Auto-Scaling & Graceful Shutdown

SPIDEX eliminates common high-concurrency failure modes (channel-close panics, worker starvation, timer leaks, and file-descriptor storms):

- **Work Accounting**: Separate `crawlWorkWg` and `dlWorkWg` track in-flight work items (including delayed retries). Workers exit naturally when all work reaches zero or when `ctx` is cancelled.
- **No Closing Active Channels**: `s.Stop()` uses `sync.Once` to cancel the root `context.Context`. Workers and retry goroutines observe `<-s.ctx.Done()`, making send-on-closed-channel panics structurally impossible.
- **Dynamic Auto-Scaler**: Periodically checks aggregate download queue utilization; when pressure exceeds `-scale` threshold (`70%`) and goroutine headroom permits, spawns additional download workers up to `-max-dl-workers`.
- **Goroutine Watchdog**: Monitors `runtime.NumGoroutine()` every 2 seconds, triggers `runtime.GC()` above `-max-goroutines`, and initiates graceful cancellation on sustained or `2×` spikes.
- **Buffered Logging**: Visited URLs and downloaded URLs write through mutex-protected 64 KB `bufio.Writer` instances flushed every 5 seconds and drained cleanly on exit (zero per-URL goroutine/open-file storms).

<p align="center">
  <img src="docs/diagrams/concurrency_lifecycle.svg" alt="Concurrency Model and Graceful Shutdown" width="100%">
</p>

> Diagram sources & raster exports: [`concurrency_lifecycle.dot`](docs/diagrams/concurrency_lifecycle.dot) · [`concurrency_lifecycle.svg`](docs/diagrams/concurrency_lifecycle.svg) · [`concurrency_lifecycle.png`](docs/diagrams/concurrency_lifecycle.png)

---

## Interactive Ratatui TUI (`spidex-tui`)

SPIDEX includes a full-featured terminal dashboard in [`tui/`](tui/) built with **[Ratatui](https://ratatui.rs/)** (Rust + Crossterm). Rather than compromising the Go crawler's zero-dependency monolith, `spidex-tui` communicates with `spidex -json-stream` over a clean bidirectional stdio pipe:

- **NDJSON Telemetry Stream (`stdout`)**: `spidex` emits 4 Hz structured JSON snapshots (`status`), startup metadata (`banner`), real-time document events (`download`, `duplicate`, `invalid`, `scale`, `control`), and a final `summary`.
- **Live Control Channel (`stdin`)**: `spidex-tui` sends live commands (`pause`, `resume`, `scale +4`, `stop`) directly to the running Go engine without restarting the crawl.

### Animated TUI Walkthrough

<p align="center">
  <img src="docs/screenshots/tui_demo.gif" alt="SPIDEX Ratatui TUI Live Walkthrough" width="100%">
</p>

### TUI Screenshot Gallery

| Live Dashboard (KPIs, Sparklines, Gauges & Multi-NIC) | Downloaded Documents Table |
| :---: | :---: |
| <img src="docs/screenshots/tui_dashboard.png" alt="SPIDEX Dashboard" width="100%"> | <img src="docs/screenshots/tui_downloads.png" alt="SPIDEX Downloads Table" width="100%"> |

| Activity Log & Session Controls | In-TUI New Crawl Launcher Modal |
| :---: | :---: |
| <img src="docs/screenshots/tui_logs.png" alt="SPIDEX Logs and Controls" width="100%"> | <img src="docs/screenshots/tui_launch_modal.png" alt="SPIDEX Launch Modal" width="100%"> |

### TUI <-> Go Control & Telemetry Bridge

<p align="center">
  <img src="docs/diagrams/tui_protocol.svg" alt="Ratatui TUI to Go Crawler NDJSON Protocol" width="100%">
</p>

> Diagram sources & raster exports: [`tui_protocol.dot`](docs/diagrams/tui_protocol.dot) · [`tui_protocol.svg`](docs/diagrams/tui_protocol.svg) · [`tui_protocol.png`](docs/diagrams/tui_protocol.png)

### Running the TUI

```bash
# Build both the Go crawler and the Rust Ratatui TUI
make build tui

# Preview the dashboard immediately in animated offline demo mode
./spidex-tui --demo

# Launch a live crawl interactively (opens in-TUI configuration modal)
./spidex-tui

# Or pass spidex flags directly to start crawling immediately
./spidex-tui -url https://example.edu/research -out ./papers -depth 4 -crawl-workers 12
```

### TUI Views & Keybindings

| Key | Action |
| --- | --- |
| `1` / `2` / `3` or `Tab` | Switch between **Dashboard** (KPIs, sparklines, gauges, NIC table, live feed), **Downloads** (scrollable table), and **Logs & Session Info** |
| `p` | Pause / Resume the running Go `spidex` engine in real time |
| `+` / `=` | Dynamically scale `+4` download workers on the fly |
| `n` | Open the in-TUI **New Crawl** configuration modal |
| `j` / `k` or `↑` / `↓` | Scroll the Downloads table or Activity Log |
| `?` / `Esc` | Toggle or dismiss help overlay / modal |
| `q` / `Ctrl+C` | Send graceful `stop` command to `spidex`, flush logs, and restore terminal |

---

## Installation

### Download a Prebuilt Release Binary

Grab the latest binary for your OS/architecture from the [Releases](https://github.com/danindiana/spidex-crawler/releases) page:

```bash
# Example for Linux amd64
curl -L -o spidex https://github.com/danindiana/spidex-crawler/releases/latest/download/spidex-linux-amd64
chmod +x spidex
./spidex -version
```

### Build from Source (Go 1.24+)

```bash
git clone https://github.com/danindiana/spidex-crawler.git
cd spidex-crawler
make build
./spidex -version
```

Or install directly with `go install`:

```bash
go install github.com/danindiana/spidex-crawler@latest
```

---

## Quick Start & Usage Examples

### 1. Standard Polite PDF Harvest

Crawl a university or research site up to depth 4, saving deduplicated PDFs into `./papers`:

```bash
./spidex \
  -url https://example.edu/research \
  -out ./papers \
  -depth 4 \
  -crawl-workers 8 \
  -dl-workers 8 \
  -rate 10 \
  -robots \
  -v
```

### 2. Extensionless PDF Discovery (Cached `HEAD` Probing)

Many digital libraries serve PDFs from URLs like `/download?id=12345` without a `.pdf` suffix. Enable `-probe-head` to inspect `Content-Type` and `Content-Disposition` headers (cached per URL so each link is probed at most once):

```bash
./spidex \
  -url https://journals.example.org/archive \
  -out ./journal_pdfs \
  -probe-head \
  -strict-pdf \
  -dedup
```

### 3. Multi-NIC High-Throughput Harvest

Bind HTTP clients across all active physical network interfaces (or specific interfaces with `-nics`) with auto-scaling download workers:

```bash
./spidex \
  -url https://mirror.example.org/docs \
  -out /mnt/nvme/docs \
  -multi-nic \
  -nics eth0,enp3s0f0 \
  -crawl-workers 24 \
  -dl-workers 32 \
  -max-dl-workers 128 \
  -rate 0 \
  -delay 10ms \
  -queue-size 50000
```

### 4. Multi-Format Document Harvesting

Collect PDFs, PostScript, EPUB, and DOCX files (disabling `-strict-pdf` only if non-PDF extensions are mixed, though `-strict-pdf` automatically restricts magic-byte checks to PDF targets):

```bash
./spidex \
  -url https://docs.example.org \
  -out ./corpus \
  -ext ".pdf,.epub,.docx,.ps" \
  -depth 6
```

### 5. Interactive Mode

Run `./spidex` with no `-url` flag to enter the starting URL and output directory interactively:

```bash
./spidex
```

---

## CLI Flag Reference

| Flag | Default | Description |
| --- | --- | --- |
| `-url` | *(interactive)* | Starting URL to crawl (auto-prepends `https://` if scheme is omitted) |
| `-out` | `downloads` | Output directory for saved documents |
| `-log-dir` | `logs` | Directory for timestamped visited/download logs |
| `-logs` | `true` | Enable buffered visited & downloaded URL logs |
| `-depth` | `5` | Maximum crawl depth (`-1` for unlimited) |
| `-crawl-workers` | `8` | Number of concurrent HTML crawl workers |
| `-dl-workers` | `8` | Initial number of document download workers |
| `-max-dl-workers` | `64` | Upper bound for dynamic download worker auto-scaling |
| `-queue-size` | `20000` | Capacity for bounded crawl and download queues |
| `-rate` | `10` | Global HTTP rate limit in requests/sec (`0` = unlimited) |
| `-delay` | `50ms` | Base politeness delay per crawled page (plus random jitter) |
| `-timeout` | `20s` | Per-page HTTP request timeout |
| `-dl-timeout` | `60s` | Per-document streaming download timeout |
| `-retries` | `2` | Maximum retries for `429`, `5xx`, and transient network errors |
| `-ext` | `.pdf` | Comma-separated target document extensions |
| `-same-domain` | `true` | Restrict HTML crawling to the starting domain |
| `-subdomains` | `true` | Allow subdomains when `-same-domain` is enabled |
| `-exclude` | `(?i)(login\|signup\|logout\|/search\|/cart\|/my-account)` | Regex pattern of URLs to skip |
| `-probe-head` | `false` | Send cached `HEAD` requests to discover extensionless PDFs |
| `-strict-pdf` | `true` | Verify `%PDF-` magic bytes and reject HTML error pages |
| `-dedup` | `true` | Deduplicate downloaded files by SHA-256 content digest |
| `-robots` | `false` | Fetch and honor `robots.txt` `Disallow` directives |
| `-insecure` | `false` | Skip TLS certificate verification (for broken/self-signed certs) |
| `-multi-nic` | `false` | Bind HTTP client pools across all active physical IPv4 interfaces |
| `-nics` | *(all active)* | Comma-separated interface names to bind (implies `-multi-nic`) |
| `-bloom-cap` | `2000000` | Expected URL capacity for Bloom filter sizing (~10 bits/item) |
| `-max-goroutines` | `5000` | Goroutine watchdog limit |
| `-v` | `false` | Verbose per-file download and auto-scaler logs |
| `-json-stream` | `false` | Emit NDJSON telemetry/events on stdout and accept control commands (`pause`, `resume`, `scale +N`, `stop`) on stdin |
| `-status-interval` | `4s` (`250ms` in `-json-stream`) | Telemetry status reporting interval |
| `-version` | `false` | Print version, commit, build date, and Go runtime version |

---

## Multi-NIC High-Throughput Tuning

When running SPIDEX on multi-core Linux servers with multiple physical NICs (e.g., dual 10GbE):

1. **Bloom Filter Memory Sizing**: `-bloom-cap 2000000` uses only **~2.4 MB RAM** (`10 bits × capacity`) at ~1% false-positive rate with `k=7`. For 20M URLs, set `-bloom-cap 20000000` (~24 MB RAM).
2. **NIC Binding**: Use `-multi-nic` to automatically ignore `lo`, `docker*`, `vir*`, `br-*`, `veth*`, and `tun*` interfaces, or explicitly pin interfaces via `-nics enp3s0f0,enp3s0f1`.
3. **File Descriptor Limits**: Go 1.19+ automatically raises the soft `RLIMIT_NOFILE` limit to the system hard limit at startup. Ensure `ulimit -Hn` is at least `65536` for heavy concurrency.
4. **Buffer Reuse**: Downloads use a `sync.Pool` of 256 KB buffers rather than allocating per-request multi-MB buffers, keeping GC pause times low even at 100+ concurrent downloads.

---

## Telemetry & Output Logs

During execution, SPIDEX prints periodic live status lines every 4 seconds:

```text
[STATUS] Pages:412 | CrawlQ:1840 | DL:129 (Dup:14 Fail:2 Q:310 W:24) | 48.62 Mbps | Fast:76% | HLL:~3890 | G:41
```

Upon completion (or `Ctrl-C` graceful shutdown), SPIDEX flushes all buffered logs and prints a comprehensive summary:

```text
======================= SPIDEX SUMMARY ==========================
 Duration         : 1m14.23s
 Pages Crawled    : 1,248
 Unique URLs      : 9,412 (Bloom) | ~9,385 (HyperLogLog)
 Documents Saved  : 312 (482.4 MB)
 Deduplicated     : 29 | Invalid: 7 | Failed: 3 | Retries: 11
 Throughput       : 16.81 pages/s | 4.20 docs/s | 52.01 Mbps
 Two-Tier Parser  : Fast 964 pages (avg 28µs, 77.2%) | Slow 284 pages (avg 214µs)
 Peak Resources   : 32 DL workers | 48 goroutines | Alloc 18.4 MB
=================================================================
```

When `-logs` is enabled, timestamped logs are written to `-log-dir`:
- `logs/visited_YYYYMMDD_HHMMSS.txt` — discovered canonical URLs
- `logs/downloads_YYYYMMDD_HHMMSS.txt` — completed document URLs

---

## Building, Testing & Regenerating Diagrams

```bash
# Run go vet, race-detector unit & end-to-end tests, and build binary
make all

# Run tests with race detector and coverage
go test -race -v -cover ./...

# Cross-compile release binaries + SHA-256 checksums into dist/
make release

# Regenerate all Graphviz SVG and PNG diagrams in docs/diagrams/
make diagrams

# Regenerate Ratatui PNG screenshots and animated GIF in docs/screenshots/
make screenshots
```

---

## License

Released under the [MIT License](LICENSE).
