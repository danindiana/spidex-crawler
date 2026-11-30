use serde::Deserialize;

/// NDJSON event emitted by `spidex -json-stream`.
#[derive(Debug, Clone, Deserialize)]
pub struct StreamEvent {
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(default)]
    pub ts: String,
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub start_url: String,
    #[serde(default)]
    pub output_dir: String,
    #[serde(default)]
    pub max_depth: i32,
    #[serde(default)]
    pub crawl_workers: i32,
    #[serde(default)]
    pub max_dl_workers: i32,
    #[serde(default)]
    pub bloom_cap: u64,
    #[serde(default)]
    pub bloom_bytes: u64,
    #[serde(default)]
    pub interfaces: Vec<NicStatus>,
    #[serde(default)]
    pub status: Option<StatusSnapshot>,
    #[serde(default)]
    pub file: String,
    #[serde(default)]
    pub url: String,
    #[serde(default)]
    pub bytes: i64,
    #[serde(default)]
    pub delta: i32,
    #[serde(default)]
    pub active_workers: i64,
    #[serde(default)]
    pub utilization: f64,
    #[serde(default)]
    pub message: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct NicStatus {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub ip: String,
    #[serde(default)]
    pub speed: String,
    #[serde(default)]
    pub queued: usize,
    #[serde(default)]
    pub cap: usize,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct StatusSnapshot {
    #[serde(default)]
    pub paused: bool,
    #[serde(default)]
    pub elapsed_ms: i64,
    #[serde(default)]
    pub pages_crawled: i64,
    #[serde(default)]
    pub links_discovered: i64,
    #[serde(default)]
    pub crawl_queue: usize,
    #[serde(default)]
    pub crawl_queue_cap: usize,
    #[serde(default)]
    pub dl_queue: usize,
    #[serde(default)]
    pub dl_queue_cap: usize,
    #[serde(default)]
    pub priority_queue: usize,
    #[serde(default)]
    pub dl_success: i64,
    #[serde(default)]
    pub dl_duplicates: i64,
    #[serde(default)]
    pub dl_invalid: i64,
    #[serde(default)]
    pub dl_failed: i64,
    #[serde(default)]
    pub dl_retries: i64,
    #[serde(default)]
    pub http_errors: i64,
    #[serde(default)]
    pub bytes_downloaded: i64,
    #[serde(default)]
    pub mbps: f64,
    #[serde(default)]
    pub pages_per_sec: f64,
    #[serde(default)]
    pub active_dl_workers: i64,
    #[serde(default)]
    pub peak_dl_workers: i64,
    #[serde(default)]
    pub goroutines: usize,
    #[serde(default)]
    pub peak_goroutines: i64,
    #[serde(default)]
    pub alloc_bytes: u64,
    #[serde(default)]
    pub fast_pages: u64,
    #[serde(default)]
    pub fast_avg_us: u64,
    #[serde(default)]
    pub slow_pages: u64,
    #[serde(default)]
    pub slow_avg_us: u64,
    #[serde(default)]
    pub fast_percent: f64,
    #[serde(default)]
    pub hll_estimate: u64,
    #[serde(default)]
    pub bloom_count: u64,
    #[serde(default)]
    pub dropped_pages: i64,
    #[serde(default)]
    pub dropped_dls: i64,
    #[serde(default)]
    pub nic_queues: Vec<NicStatus>,
}

/// Internal messages sent from the `spidex` child reader thread into the TUI loop.
#[derive(Debug, Clone)]
pub enum BackendMsg {
    Event(StreamEvent),
    Stderr(String),
}

pub fn format_bytes(bytes: u64) -> String {
    const UNIT: f64 = 1024.0;
    let b = bytes as f64;
    if b < UNIT {
        return format!("{bytes} B");
    }
    let units = ["KB", "MB", "GB", "TB", "PB"];
    let mut val = b / UNIT;
    let mut idx = 0;
    while val >= UNIT && idx < units.len() - 1 {
        val /= UNIT;
        idx += 1;
    }
    format!("{val:.1} {}", units[idx])
}

pub fn format_elapsed(ms: i64) -> String {
    let total_secs = (ms.max(0)) / 1000;
    let h = total_secs / 3600;
    let m = (total_secs % 3600) / 60;
    let s = total_secs % 60;
    if h > 0 {
        format!("{h:02}:{m:02}:{s:02}")
    } else {
        format!("{m:02}:{s:02}")
    }
}
