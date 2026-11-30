use std::collections::VecDeque;

use crate::protocol::{NicStatus, StatusSnapshot, StreamEvent};

pub const HISTORY_CAP: usize = 80;
pub const MAX_EVENTS: usize = 500;
pub const MAX_DOWNLOADS: usize = 500;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RunState {
    Idle,
    Running,
    Paused,
    Stopping,
    Finished,
    Demo,
}

impl RunState {
    pub fn label(self) -> &'static str {
        match self {
            RunState::Idle => "IDLE",
            RunState::Running => "RUNNING",
            RunState::Paused => "PAUSED",
            RunState::Stopping => "STOPPING",
            RunState::Finished => "FINISHED",
            RunState::Demo => "DEMO MODE",
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ActiveTab {
    Dashboard = 0,
    Downloads = 1,
    Logs = 2,
}

impl ActiveTab {
    pub fn next(self) -> Self {
        match self {
            ActiveTab::Dashboard => ActiveTab::Downloads,
            ActiveTab::Downloads => ActiveTab::Logs,
            ActiveTab::Logs => ActiveTab::Dashboard,
        }
    }

    pub fn prev(self) -> Self {
        match self {
            ActiveTab::Dashboard => ActiveTab::Logs,
            ActiveTab::Downloads => ActiveTab::Dashboard,
            ActiveTab::Logs => ActiveTab::Downloads,
        }
    }
}

#[derive(Debug, Clone)]
pub struct DownloadRecord {
    pub time: String,
    pub file: String,
    pub bytes: u64,
    pub url: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EventLevel {
    Info,
    Success,
    Warn,
    Error,
}

#[derive(Debug, Clone)]
pub struct ActivityEntry {
    pub time: String,
    pub tag: &'static str,
    pub level: EventLevel,
    pub message: String,
}

#[derive(Debug, Clone)]
pub struct LaunchForm {
    pub url: String,
    pub output_dir: String,
    pub depth: String,
    pub crawl_workers: String,
    pub dl_workers: String,
    pub focused: usize, // 0..=4
    pub error: Option<String>,
}

impl Default for LaunchForm {
    fn default() -> Self {
        Self {
            url: String::from("https://"),
            output_dir: String::from("downloads"),
            depth: String::from("5"),
            crawl_workers: String::from("8"),
            dl_workers: String::from("8"),
            focused: 0,
            error: None,
        }
    }
}

impl LaunchForm {
    pub fn active_field_mut(&mut self) -> &mut String {
        match self.focused {
            0 => &mut self.url,
            1 => &mut self.output_dir,
            2 => &mut self.depth,
            3 => &mut self.crawl_workers,
            _ => &mut self.dl_workers,
        }
    }

    pub fn next_field(&mut self) {
        self.focused = (self.focused + 1) % 5;
    }

    pub fn prev_field(&mut self) {
        self.focused = if self.focused == 0 { 4 } else { self.focused - 1 };
    }

    pub fn build_spidex_args(&self) -> Result<Vec<String>, String> {
        let u = self.url.trim();
        if u.is_empty() || u == "https://" || u == "http://" {
            return Err("Please enter a valid starting URL".into());
        }
        let mut args = vec![
            "-url".into(),
            u.into(),
            "-out".into(),
            if self.output_dir.trim().is_empty() {
                "downloads".into()
            } else {
                self.output_dir.trim().into()
            },
        ];
        if let Ok(d) = self.depth.trim().parse::<i32>() {
            args.push("-depth".into());
            args.push(d.to_string());
        }
        if let Ok(cw) = self.crawl_workers.trim().parse::<i32>() {
            if cw > 0 {
                args.push("-crawl-workers".into());
                args.push(cw.to_string());
            }
        }
        if let Ok(dw) = self.dl_workers.trim().parse::<i32>() {
            if dw > 0 {
                args.push("-dl-workers".into());
                args.push(dw.to_string());
            }
        }
        Ok(args)
    }
}

pub struct App {
    pub state: RunState,
    pub tab: ActiveTab,
    pub show_help: bool,
    pub show_launch: bool,
    pub launch_form: LaunchForm,

    // Session metadata from banner
    pub version: String,
    pub start_url: String,
    pub output_dir: String,
    pub max_depth: i32,
    pub crawl_workers: i32,
    pub max_dl_workers: i32,
    pub bloom_cap: u64,
    pub bloom_bytes: u64,

    // Live telemetry
    pub status: StatusSnapshot,
    pub mbps_history: VecDeque<u64>,
    pub pps_history: VecDeque<u64>,
    pub downloads: VecDeque<DownloadRecord>,
    pub events: VecDeque<ActivityEntry>,

    // Scroll offsets
    pub dl_scroll: usize,
    pub log_scroll: usize,

    // Demo simulation tick counter
    pub demo_tick: u64,
}

impl App {
    pub fn new(demo: bool) -> Self {
        let mut app = Self {
            state: if demo { RunState::Demo } else { RunState::Idle },
            tab: ActiveTab::Dashboard,
            show_help: false,
            show_launch: false,
            launch_form: LaunchForm::default(),
            version: env!("CARGO_PKG_VERSION").to_string(),
            start_url: String::new(),
            output_dir: String::from("downloads"),
            max_depth: 5,
            crawl_workers: 8,
            max_dl_workers: 64,
            bloom_cap: 2_000_000,
            bloom_bytes: 2_500_000,
            status: StatusSnapshot::default(),
            mbps_history: VecDeque::with_capacity(HISTORY_CAP),
            pps_history: VecDeque::with_capacity(HISTORY_CAP),
            downloads: VecDeque::with_capacity(MAX_DOWNLOADS),
            events: VecDeque::with_capacity(MAX_EVENTS),
            dl_scroll: 0,
            log_scroll: 0,
            demo_tick: 0,
        };
        if demo {
            app.start_url = "https://research.example.edu/publications".into();
            app.output_dir = "demo_downloads".into();
            app.crawl_workers = 16;
            app.max_dl_workers = 64;
            app.push_event(
                "DEMO",
                EventLevel::Info,
                "Running interactive Ratatui demo simulator (press 'n' to launch a real crawl)",
            );
        }
        app
    }

    pub fn reset_for_new_crawl(&mut self, url_hint: &str) {
        self.state = RunState::Running;
        self.start_url = url_hint.to_string();
        self.status = StatusSnapshot::default();
        self.mbps_history.clear();
        self.pps_history.clear();
        self.downloads.clear();
        self.dl_scroll = 0;
        self.log_scroll = 0;
        self.push_event("START", EventLevel::Info, format!("Launching spidex on {url_hint}"));
    }

    pub fn apply_event(&mut self, ev: StreamEvent) {
        let short_ts = short_timestamp(&ev.ts);
        match ev.kind.as_str() {
            "banner" => {
                if !ev.version.is_empty() {
                    self.version = ev.version;
                }
                self.start_url = ev.start_url;
                self.output_dir = ev.output_dir;
                self.max_depth = ev.max_depth;
                self.crawl_workers = ev.crawl_workers;
                self.max_dl_workers = ev.max_dl_workers;
                self.bloom_cap = ev.bloom_cap;
                self.bloom_bytes = ev.bloom_bytes;
                self.status.nic_queues = ev.interfaces;
                self.state = RunState::Running;
                self.push_event(
                    "INIT",
                    EventLevel::Info,
                    format!("Connected to spidex v{} -> {}", self.version, self.start_url),
                );
            }
            "status" => {
                if let Some(snap) = ev.status {
                    self.record_status(snap);
                }
            }
            "summary" => {
                if let Some(snap) = ev.status {
                    self.record_status(snap);
                }
                self.state = RunState::Finished;
                self.push_event(
                    "DONE",
                    EventLevel::Success,
                    format!(
                        "Crawl complete: {} pages, {} docs saved ({} deduplicated)",
                        self.status.pages_crawled, self.status.dl_success, self.status.dl_duplicates
                    ),
                );
            }
            "download" => {
                let rec = DownloadRecord {
                    time: short_ts.clone(),
                    file: ev.file.clone(),
                    bytes: ev.bytes.max(0) as u64,
                    url: ev.url.clone(),
                };
                if self.downloads.len() >= MAX_DOWNLOADS {
                    self.downloads.pop_front();
                }
                self.downloads.push_back(rec);
                self.push_event(
                    "SAVE",
                    EventLevel::Success,
                    format!("{} ({})", ev.file, crate::protocol::format_bytes(ev.bytes.max(0) as u64)),
                );
            }
            "duplicate" => {
                self.push_event("DUP ", EventLevel::Warn, format!("SHA-256 duplicate skipped: {}", ev.url));
            }
            "invalid" => {
                self.push_event("SKIP", EventLevel::Warn, format!("Rejected non-PDF response: {}", ev.url));
            }
            "scale" => {
                self.push_event(
                    "SCAL",
                    EventLevel::Info,
                    format!(
                        "Scaled +{} download workers -> {} active (queue {:.1}%)",
                        ev.delta, ev.active_workers, ev.utilization
                    ),
                );
            }
            "control" => {
                match ev.message.as_str() {
                    "paused" => self.state = RunState::Paused,
                    "resumed" => self.state = RunState::Running,
                    "stopping" => self.state = RunState::Stopping,
                    _ => {}
                }
                self.push_event("CTRL", EventLevel::Info, format!("Control: {}", ev.message));
            }
            _ => {
                if !ev.message.is_empty() {
                    self.push_event("INFO", EventLevel::Info, ev.message);
                }
            }
        }
    }

    pub fn record_status(&mut self, snap: StatusSnapshot) {
        if self.state != RunState::Finished && self.state != RunState::Stopping && self.state != RunState::Demo {
            self.state = if snap.paused {
                RunState::Paused
            } else {
                RunState::Running
            };
        }
        // Store 10x scaled values so Sparkline shows smooth sub-unit resolution.
        push_ring(&mut self.mbps_history, (snap.mbps * 10.0).round().max(0.0) as u64);
        push_ring(&mut self.pps_history, (snap.pages_per_sec * 10.0).round().max(0.0) as u64);
        self.status = snap;
    }

    pub fn push_event(&mut self, tag: &'static str, level: EventLevel, msg: impl Into<String>) {
        if self.events.len() >= MAX_EVENTS {
            self.events.pop_front();
        }
        self.events.push_back(ActivityEntry {
            time: crate::protocol::format_elapsed(self.status.elapsed_ms),
            tag,
            level,
            message: msg.into(),
        });
    }

    /// Advances simulated live telemetry when running in `--demo` mode.
    pub fn tick_demo(&mut self) {
        if self.state != RunState::Demo {
            return;
        }
        self.demo_tick += 1;
        let t = self.demo_tick;
        let wave = ((t as f64) * 0.25).sin();
        let fast_add = 4 + (t % 3);
        let slow_add = 1 + (t % 2);
        let pages = self.status.pages_crawled + (fast_add + slow_add) as i64;
        let links = self.status.links_discovered + ((fast_add + slow_add) * 11) as i64;
        let mut dl_ok = self.status.dl_success;
        let mut dl_dup = self.status.dl_duplicates;
        let mut bytes_dl = self.status.bytes_downloaded;

        if t % 2 == 0 {
            let sz = 320_000 + ((t * 97_123) % 1_850_000) as i64;
            dl_ok += 1;
            bytes_dl += sz;
            let file = format!("paper_{:04}.pdf", dl_ok);
            let url = format!("https://research.example.edu/files/2026/{file}");
            if self.downloads.len() >= MAX_DOWNLOADS {
                self.downloads.pop_front();
            }
            self.downloads.push_back(DownloadRecord {
                time: crate::protocol::format_elapsed((t * 250) as i64),
                file: file.clone(),
                bytes: sz as u64,
                url,
            });
            self.push_event(
                "SAVE",
                EventLevel::Success,
                format!("{file} ({})", crate::protocol::format_bytes(sz as u64)),
            );
        }
        if t % 9 == 0 {
            dl_dup += 1;
            self.push_event("DUP ", EventLevel::Warn, "SHA-256 duplicate skipped: mirror/copy.pdf");
        }
        if t % 17 == 0 {
            self.push_event("SCAL", EventLevel::Info, "Auto-scaled +4 download workers (queue >70%)");
        }

        let elapsed_ms = (t * 250) as i64;
        let fast_pages = self.status.fast_pages + fast_add;
        let slow_pages = self.status.slow_pages + slow_add;
        let total_parsed = (fast_pages + slow_pages).max(1);
        let mbps = (38.0 + wave * 14.0).max(4.0);
        let pps = (22.0 + wave * 6.0).max(5.0);
        let active_w = (16 + ((t / 12) % 16) as i64).min(64);

        let snap = StatusSnapshot {
            paused: false,
            elapsed_ms,
            pages_crawled: pages,
            links_discovered: links,
            crawl_queue: (640.0 + wave * 280.0).max(10.0) as usize,
            crawl_queue_cap: 20000,
            dl_queue: (140.0 + wave * 80.0).max(4.0) as usize,
            dl_queue_cap: 25000,
            priority_queue: (t % 7) as usize,
            dl_success: dl_ok,
            dl_duplicates: dl_dup,
            dl_invalid: (t / 15) as i64,
            dl_failed: (t / 30) as i64,
            dl_retries: (t / 11) as i64,
            http_errors: (t / 13) as i64,
            bytes_downloaded: bytes_dl,
            mbps,
            pages_per_sec: pps,
            active_dl_workers: active_w,
            peak_dl_workers: active_w.max(self.status.peak_dl_workers),
            goroutines: (active_w as usize) + 22,
            peak_goroutines: ((active_w as i64) + 22).max(self.status.peak_goroutines),
            alloc_bytes: 18_500_000 + (t % 8) * 1_100_000,
            fast_pages,
            fast_avg_us: 26 + (t % 7),
            slow_pages,
            slow_avg_us: 184 + (t % 29),
            fast_percent: (fast_pages as f64) / (total_parsed as f64) * 100.0,
            hll_estimate: (links as u64).saturating_sub(links as u64 / 120),
            bloom_count: links as u64,
            dropped_pages: 0,
            dropped_dls: 0,
            nic_queues: vec![
                NicStatus {
                    name: "enp3s0f0".into(),
                    ip: "10.0.10.21".into(),
                    speed: "10GbE".into(),
                    queued: (72.0 + wave * 35.0).max(2.0) as usize,
                    cap: 10000,
                },
                NicStatus {
                    name: "enp3s0f1".into(),
                    ip: "10.0.10.22".into(),
                    speed: "10GbE".into(),
                    queued: (68.0 - wave * 25.0).max(2.0) as usize,
                    cap: 10000,
                },
            ],
        };
        self.record_status(snap);
    }
}

fn push_ring(buf: &mut VecDeque<u64>, val: u64) {
    if buf.len() >= HISTORY_CAP {
        buf.pop_front();
    }
    buf.push_back(val);
}

fn short_timestamp(ts: &str) -> String {
    if let Some(t_idx) = ts.find('T') {
        let rest = &ts[t_idx + 1..];
        if rest.len() >= 8 {
            return rest[..8].to_string();
        }
    }
    "--:--:--".into()
}
