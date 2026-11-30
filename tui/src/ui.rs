use ratatui::{
    layout::{Constraint, Direction, Layout, Rect},
    style::{Color, Modifier, Style},
    text::{Line, Span},
    widgets::{
        Block, Borders, Cell, Clear, Gauge, List, ListItem, Paragraph, Row, Sparkline, Table, Tabs,
        Wrap,
    },
    Frame,
};

use crate::app::{ActiveTab, App, EventLevel, RunState};
use crate::protocol::{format_bytes, format_elapsed};

// GitHub-Dark + Go-Cyan cohesive palette matching the SPIDEX logo.
const BG_DARK: Color = Color::Rgb(13, 17, 23);
const CYAN: Color = Color::Rgb(0, 173, 216);
const TEAL: Color = Color::Rgb(56, 189, 248);
const GREEN: Color = Color::Rgb(63, 185, 80);
const AMBER: Color = Color::Rgb(245, 158, 11);
const PURPLE: Color = Color::Rgb(210, 168, 255);
const RED: Color = Color::Rgb(248, 81, 73);
const MUTED: Color = Color::Rgb(139, 148, 158);
const BORDER: Color = Color::Rgb(48, 54, 61);
const TEXT: Color = Color::Rgb(230, 237, 243);

pub fn render(f: &mut Frame, app: &App) {
    let area = f.area();
    f.render_widget(Block::default().style(Style::default().bg(BG_DARK)), area);

    let root = Layout::default()
        .direction(Direction::Vertical)
        .constraints([
            Constraint::Length(3), // Header + Tabs
            Constraint::Min(12),   // Body
            Constraint::Length(1), // Footer shortcuts
        ])
        .split(area);

    render_header(f, app, root[0]);

    match app.tab {
        ActiveTab::Dashboard => render_dashboard(f, app, root[1]),
        ActiveTab::Downloads => render_downloads_tab(f, app, root[1]),
        ActiveTab::Logs => render_logs_tab(f, app, root[1]),
    }

    render_footer(f, app, root[2]);

    if app.show_launch {
        render_launch_modal(f, app, area);
    } else if app.show_help {
        render_help_modal(f, area);
    }
}

fn render_header(f: &mut Frame, app: &App, area: Rect) {
    let cols = Layout::default()
        .direction(Direction::Horizontal)
        .constraints([Constraint::Percentage(62), Constraint::Percentage(38)])
        .split(area);

    let (state_color, icon) = match app.state {
        RunState::Running => (GREEN, "●"),
        RunState::Paused => (AMBER, "⏸"),
        RunState::Stopping => (RED, "■"),
        RunState::Finished => (TEAL, "✓"),
        RunState::Demo => (PURPLE, "◆"),
        RunState::Idle => (MUTED, "○"),
    };

    let target = if app.start_url.is_empty() {
        "no target (press 'n' to launch)"
    } else {
        app.start_url.as_str()
    };

    let title_line = Line::from(vec![
        Span::styled(" SPIDEX ", Style::default().fg(BG_DARK).bg(CYAN).add_modifier(Modifier::BOLD)),
        Span::styled(format!(" v{}  ", app.version), Style::default().fg(MUTED)),
        Span::styled(format!("{icon} {} ", app.state.label()), Style::default().fg(state_color).add_modifier(Modifier::BOLD)),
        Span::styled("│ ", Style::default().fg(BORDER)),
        Span::styled(format_elapsed(app.status.elapsed_ms), Style::default().fg(TEAL)),
        Span::styled(" │ ", Style::default().fg(BORDER)),
        Span::styled(target, Style::default().fg(TEXT)),
    ]);

    let header_block = Paragraph::new(title_line).block(
        Block::default()
            .borders(Borders::ALL)
            .border_style(Style::default().fg(BORDER))
            .style(Style::default().bg(BG_DARK)),
    );
    f.render_widget(header_block, cols[0]);

    let titles = ["1: Dashboard", "2: Downloads", "3: Logs"]
        .iter()
        .map(|t| Line::from(Span::styled(*t, Style::default().fg(TEXT))))
        .collect::<Vec<_>>();

    let tabs = Tabs::new(titles)
        .select(app.tab as usize)
        .block(
            Block::default()
                .borders(Borders::ALL)
                .border_style(Style::default().fg(BORDER))
                .style(Style::default().bg(BG_DARK)),
        )
        .highlight_style(Style::default().fg(CYAN).add_modifier(Modifier::BOLD | Modifier::UNDERLINED));
    f.render_widget(tabs, cols[1]);
}

fn render_dashboard(f: &mut Frame, app: &App, area: Rect) {
    let rows = Layout::default()
        .direction(Direction::Vertical)
        .constraints([
            Constraint::Length(6), // KPI Cards
            Constraint::Length(9), // Sparklines + 3 full 3-row Gauges
            Constraint::Min(6),    // NIC Table + Live Activity
        ])
        .split(area);

    // --- Row 1: 4 KPI Cards ---
    let kpis = Layout::default()
        .direction(Direction::Horizontal)
        .constraints([
            Constraint::Percentage(25),
            Constraint::Percentage(25),
            Constraint::Percentage(25),
            Constraint::Percentage(25),
        ])
        .split(rows[0]);

    let s = &app.status;
    render_kpi_card(
        f,
        kpis[0],
        " Crawl Engine ",
        CYAN,
        vec![
            Line::from(vec![
                Span::styled("Pages: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.pages_crawled), Style::default().fg(TEXT).add_modifier(Modifier::BOLD)),
                Span::styled(format!("  ({:.1}/s)", s.pages_per_sec), Style::default().fg(GREEN)),
            ]),
            Line::from(vec![
                Span::styled("Links: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.links_discovered), Style::default().fg(TEAL)),
            ]),
            Line::from(vec![
                Span::styled("Errors: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.http_errors), Style::default().fg(if s.http_errors > 0 { AMBER } else { GREEN })),
                Span::styled(format!("  Drops: {}/{}", s.dropped_pages, s.dropped_dls), Style::default().fg(MUTED)),
            ]),
        ],
    );

    render_kpi_card(
        f,
        kpis[1],
        " Document Harvester ",
        GREEN,
        vec![
            Line::from(vec![
                Span::styled("Saved: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.dl_success), Style::default().fg(GREEN).add_modifier(Modifier::BOLD)),
                Span::styled(format!("  ({})", format_bytes(s.bytes_downloaded.max(0) as u64)), Style::default().fg(TEXT)),
            ]),
            Line::from(vec![
                Span::styled("Speed: ", Style::default().fg(MUTED)),
                Span::styled(format!("{:.2} Mbps", s.mbps), Style::default().fg(CYAN).add_modifier(Modifier::BOLD)),
                Span::styled(format!("  Retries: {}", s.dl_retries), Style::default().fg(MUTED)),
            ]),
            Line::from(vec![
                Span::styled("Dup: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.dl_duplicates), Style::default().fg(PURPLE)),
                Span::styled("  Inv: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.dl_invalid), Style::default().fg(AMBER)),
                Span::styled("  Fail: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.dl_failed), Style::default().fg(if s.dl_failed > 0 { RED } else { MUTED })),
            ]),
        ],
    );

    render_kpi_card(
        f,
        kpis[2],
        " Frontier & Tokenizer ",
        PURPLE,
        vec![
            Line::from(vec![
                Span::styled("Bloom: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.bloom_count), Style::default().fg(TEXT)),
                Span::styled(format!(" ({})", format_bytes(app.bloom_bytes)), Style::default().fg(MUTED)),
            ]),
            Line::from(vec![
                Span::styled("HLL ~: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.hll_estimate), Style::default().fg(PURPLE).add_modifier(Modifier::BOLD)),
                Span::styled(" unique", Style::default().fg(MUTED)),
            ]),
            Line::from(vec![
                Span::styled("Fast: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}µs", s.fast_avg_us), Style::default().fg(GREEN)),
                Span::styled("  Slow: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}µs", s.slow_avg_us), Style::default().fg(TEAL)),
            ]),
        ],
    );

    render_kpi_card(
        f,
        kpis[3],
        " Workers & Runtime ",
        AMBER,
        vec![
            Line::from(vec![
                Span::styled("DL Workers: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}/{}", s.active_dl_workers, app.max_dl_workers), Style::default().fg(AMBER).add_modifier(Modifier::BOLD)),
                Span::styled(format!(" (pk {})", s.peak_dl_workers), Style::default().fg(MUTED)),
            ]),
            Line::from(vec![
                Span::styled("Goroutines: ", Style::default().fg(MUTED)),
                Span::styled(format!("{}", s.goroutines), Style::default().fg(TEXT)),
                Span::styled(format!(" (pk {})", s.peak_goroutines), Style::default().fg(MUTED)),
            ]),
            Line::from(vec![
                Span::styled("Heap Alloc: ", Style::default().fg(MUTED)),
                Span::styled(format_bytes(s.alloc_bytes), Style::default().fg(TEAL)),
            ]),
        ],
    );

    // --- Row 2: Sparklines (left) + Gauges (right) ---
    let mid = Layout::default()
        .direction(Direction::Horizontal)
        .constraints([Constraint::Percentage(55), Constraint::Percentage(45)])
        .split(rows[1]);

    let sparks = Layout::default()
        .direction(Direction::Horizontal)
        .constraints([Constraint::Percentage(50), Constraint::Percentage(50)])
        .split(mid[0]);

    let mbps_data: Vec<u64> = app.mbps_history.iter().copied().collect();
    let mbps_spark = Sparkline::default()
        .block(
            Block::default()
                .title(Span::styled(format!(" Bandwidth ({:.2} Mbps) ", s.mbps), Style::default().fg(CYAN)))
                .borders(Borders::ALL)
                .border_style(Style::default().fg(BORDER)),
        )
        .data(&mbps_data)
        .style(Style::default().fg(CYAN));
    f.render_widget(mbps_spark, sparks[0]);

    let pps_data: Vec<u64> = app.pps_history.iter().copied().collect();
    let pps_spark = Sparkline::default()
        .block(
            Block::default()
                .title(Span::styled(format!(" Crawl Rate ({:.1} pages/s) ", s.pages_per_sec), Style::default().fg(GREEN)))
                .borders(Borders::ALL)
                .border_style(Style::default().fg(BORDER)),
        )
        .data(&pps_data)
        .style(Style::default().fg(GREEN));
    f.render_widget(pps_spark, sparks[1]);

    let gauges = Layout::default()
        .direction(Direction::Vertical)
        .constraints([
            Constraint::Length(3),
            Constraint::Length(3),
            Constraint::Length(3),
        ])
        .split(mid[1]);

    let crawl_ratio = ratio(s.crawl_queue, s.crawl_queue_cap);
    let crawl_gauge = Gauge::default()
        .block(Block::default().title(" Crawl Queue ").borders(Borders::ALL).border_style(Style::default().fg(BORDER)))
        .gauge_style(Style::default().fg(CYAN).bg(Color::Rgb(24, 30, 39)))
        .ratio(crawl_ratio)
        .label(format!("{}/{} ({:.1}%)", s.crawl_queue, s.crawl_queue_cap, crawl_ratio * 100.0));
    f.render_widget(crawl_gauge, gauges[0]);

    let dl_ratio = ratio(s.dl_queue, s.dl_queue_cap);
    let dl_gauge = Gauge::default()
        .block(Block::default().title(" Download + Priority Queue ").borders(Borders::ALL).border_style(Style::default().fg(BORDER)))
        .gauge_style(Style::default().fg(AMBER).bg(Color::Rgb(24, 30, 39)))
        .ratio(dl_ratio)
        .label(format!("{} (prio {}) / {}", s.dl_queue, s.priority_queue, s.dl_queue_cap));
    f.render_widget(dl_gauge, gauges[1]);

    let fast_ratio = (s.fast_percent / 100.0).clamp(0.0, 1.0);
    let tier_gauge = Gauge::default()
        .block(Block::default().title(" Two-Tier Tokenizer (Fast vs Slow) ").borders(Borders::ALL).border_style(Style::default().fg(BORDER)))
        .gauge_style(Style::default().fg(GREEN).bg(Color::Rgb(27, 35, 56)))
        .ratio(fast_ratio)
        .label(format!("Fast {:.1}% ({}) | Slow {:.1}% ({})", s.fast_percent, s.fast_pages, 100.0 - s.fast_percent, s.slow_pages));
    f.render_widget(tier_gauge, gauges[2]);

    // --- Row 3: NIC Table (left) + Live Activity Log (right) ---
    let bottom = Layout::default()
        .direction(Direction::Horizontal)
        .constraints([Constraint::Percentage(38), Constraint::Percentage(62)])
        .split(rows[2]);

    render_nic_table(f, app, bottom[0]);
    render_event_feed(f, app, bottom[1], true);
}

fn render_kpi_card(f: &mut Frame, area: Rect, title: &str, accent: Color, lines: Vec<Line<'static>>) {
    let p = Paragraph::new(lines).block(
        Block::default()
            .title(Span::styled(title, Style::default().fg(accent).add_modifier(Modifier::BOLD)))
            .borders(Borders::ALL)
            .border_style(Style::default().fg(BORDER))
            .style(Style::default().bg(BG_DARK)),
    );
    f.render_widget(p, area);
}

fn render_nic_table(f: &mut Frame, app: &App, area: Rect) {
    let header = Row::new(["NIC", "IP", "Link", "Queue"])
        .style(Style::default().fg(CYAN).add_modifier(Modifier::BOLD));

    let rows: Vec<Row> = if app.status.nic_queues.is_empty() {
        vec![Row::new(["default", "auto", "auto", "0/0"]).style(Style::default().fg(MUTED))]
    } else {
        app.status
            .nic_queues
            .iter()
            .map(|nic| {
                Row::new(vec![
                    Cell::from(nic.name.clone()).style(Style::default().fg(TEXT)),
                    Cell::from(nic.ip.clone()).style(Style::default().fg(TEAL)),
                    Cell::from(nic.speed.clone()).style(Style::default().fg(GREEN)),
                    Cell::from(format!("{}/{}", nic.queued, nic.cap)).style(Style::default().fg(AMBER)),
                ])
            })
            .collect()
    };

    let table = Table::new(
        rows,
        [
            Constraint::Percentage(26),
            Constraint::Percentage(32),
            Constraint::Percentage(18),
            Constraint::Percentage(24),
        ],
    )
    .header(header)
    .block(
        Block::default()
            .title(Span::styled(" Multi-NIC Interfaces ", Style::default().fg(TEAL).add_modifier(Modifier::BOLD)))
            .borders(Borders::ALL)
            .border_style(Style::default().fg(BORDER))
            .style(Style::default().bg(BG_DARK)),
    );
    f.render_widget(table, area);
}

fn render_event_feed(f: &mut Frame, app: &App, area: Rect, tail_latest: bool) {
    let visible = area.height.saturating_sub(2) as usize;
    let total = app.events.len();
    let skip = if tail_latest {
        total.saturating_sub(visible)
    } else {
        app.log_scroll.min(total.saturating_sub(1))
    };

    let items: Vec<ListItem> = app
        .events
        .iter()
        .skip(skip)
        .take(visible.max(1))
        .map(|ev| {
            let tag_color = match ev.level {
                EventLevel::Success => GREEN,
                EventLevel::Warn => AMBER,
                EventLevel::Error => RED,
                EventLevel::Info => CYAN,
            };
            ListItem::new(Line::from(vec![
                Span::styled(format!("{} ", ev.time), Style::default().fg(MUTED)),
                Span::styled(format!("[{}] ", ev.tag), Style::default().fg(tag_color).add_modifier(Modifier::BOLD)),
                Span::styled(ev.message.clone(), Style::default().fg(TEXT)),
            ]))
        })
        .collect();

    let title = if tail_latest {
        format!(" Live Activity ({total}) ")
    } else {
        format!(" Activity Log ({total} entries, ↑/↓ scroll) ")
    };

    let list = List::new(items).block(
        Block::default()
            .title(Span::styled(title, Style::default().fg(CYAN).add_modifier(Modifier::BOLD)))
            .borders(Borders::ALL)
            .border_style(Style::default().fg(BORDER))
            .style(Style::default().bg(BG_DARK)),
    );
    f.render_widget(list, area);
}

fn render_downloads_tab(f: &mut Frame, app: &App, area: Rect) {
    let header = Row::new(["Time", "Filename", "Size", "Source URL"])
        .style(Style::default().fg(GREEN).add_modifier(Modifier::BOLD));

    let total = app.downloads.len();
    let visible = area.height.saturating_sub(3) as usize;
    let skip = app.dl_scroll.min(total.saturating_sub(1));

    let rows: Vec<Row> = app
        .downloads
        .iter()
        .rev()
        .skip(skip)
        .take(visible.max(1))
        .map(|d| {
            Row::new(vec![
                Cell::from(d.time.clone()).style(Style::default().fg(MUTED)),
                Cell::from(d.file.clone()).style(Style::default().fg(GREEN)),
                Cell::from(format_bytes(d.bytes)).style(Style::default().fg(CYAN)),
                Cell::from(d.url.clone()).style(Style::default().fg(TEXT)),
            ])
        })
        .collect();

    let title = format!(
        " Downloaded Documents ({} saved, {} total, ↑/↓ scroll) ",
        app.status.dl_success,
        format_bytes(app.status.bytes_downloaded.max(0) as u64)
    );

    let table = Table::new(
        rows,
        [
            Constraint::Length(10),
            Constraint::Percentage(30),
            Constraint::Length(12),
            Constraint::Percentage(58),
        ],
    )
    .header(header)
    .block(
        Block::default()
            .title(Span::styled(title, Style::default().fg(GREEN).add_modifier(Modifier::BOLD)))
            .borders(Borders::ALL)
            .border_style(Style::default().fg(BORDER))
            .style(Style::default().bg(BG_DARK)),
    );
    f.render_widget(table, area);
}

fn render_logs_tab(f: &mut Frame, app: &App, area: Rect) {
    let cols = Layout::default()
        .direction(Direction::Horizontal)
        .constraints([Constraint::Percentage(68), Constraint::Percentage(32)])
        .split(area);

    render_event_feed(f, app, cols[0], false);

    let info = vec![
        Line::from(Span::styled("Session Parameters", Style::default().fg(CYAN).add_modifier(Modifier::BOLD))),
        Line::from(""),
        Line::from(vec![Span::styled("Target URL   : ", Style::default().fg(MUTED)), Span::styled(app.start_url.clone(), Style::default().fg(TEXT))]),
        Line::from(vec![Span::styled("Output Dir   : ", Style::default().fg(MUTED)), Span::styled(app.output_dir.clone(), Style::default().fg(TEXT))]),
        Line::from(vec![Span::styled("Max Depth    : ", Style::default().fg(MUTED)), Span::styled(format!("{}", app.max_depth), Style::default().fg(TEXT))]),
        Line::from(vec![Span::styled("Crawl Pool   : ", Style::default().fg(MUTED)), Span::styled(format!("{} workers", app.crawl_workers), Style::default().fg(TEXT))]),
        Line::from(vec![Span::styled("Max DL Pool  : ", Style::default().fg(MUTED)), Span::styled(format!("{} workers", app.max_dl_workers), Style::default().fg(TEXT))]),
        Line::from(vec![Span::styled("Bloom Cap    : ", Style::default().fg(MUTED)), Span::styled(format!("{}", app.bloom_cap), Style::default().fg(TEXT))]),
        Line::from(""),
        Line::from(Span::styled("Live Controls", Style::default().fg(AMBER).add_modifier(Modifier::BOLD))),
        Line::from(Span::styled("p        Pause / Resume crawl", Style::default().fg(TEXT))),
        Line::from(Span::styled("+        Scale +4 download workers", Style::default().fg(TEXT))),
        Line::from(Span::styled("n        Launch new crawl dialog", Style::default().fg(TEXT))),
        Line::from(Span::styled("Tab/1-3  Switch views", Style::default().fg(TEXT))),
        Line::from(Span::styled("j/k ↑/↓  Scroll table / logs", Style::default().fg(TEXT))),
        Line::from(Span::styled("q        Graceful shutdown & exit", Style::default().fg(TEXT))),
    ];

    let panel = Paragraph::new(info).wrap(Wrap { trim: false }).block(
        Block::default()
            .title(Span::styled(" Session & Controls ", Style::default().fg(AMBER).add_modifier(Modifier::BOLD)))
            .borders(Borders::ALL)
            .border_style(Style::default().fg(BORDER))
            .style(Style::default().bg(BG_DARK)),
    );
    f.render_widget(panel, cols[1]);
}

fn render_footer(f: &mut Frame, app: &App, area: Rect) {
    let pause_hint = if app.state == RunState::Paused { "Resume" } else { "Pause" };
    let line = Line::from(vec![
        Span::styled(" [p] ", Style::default().fg(CYAN).add_modifier(Modifier::BOLD)),
        Span::styled(format!("{pause_hint}  "), Style::default().fg(MUTED)),
        Span::styled("[+] ", Style::default().fg(GREEN).add_modifier(Modifier::BOLD)),
        Span::styled("Scale +4  ", Style::default().fg(MUTED)),
        Span::styled("[Tab/1-3] ", Style::default().fg(TEAL).add_modifier(Modifier::BOLD)),
        Span::styled("Views  ", Style::default().fg(MUTED)),
        Span::styled("[n] ", Style::default().fg(AMBER).add_modifier(Modifier::BOLD)),
        Span::styled("New Crawl  ", Style::default().fg(MUTED)),
        Span::styled("[?] ", Style::default().fg(PURPLE).add_modifier(Modifier::BOLD)),
        Span::styled("Help  ", Style::default().fg(MUTED)),
        Span::styled("[q] ", Style::default().fg(RED).add_modifier(Modifier::BOLD)),
        Span::styled("Quit", Style::default().fg(MUTED)),
    ]);
    f.render_widget(Paragraph::new(line).style(Style::default().bg(BG_DARK)), area);
}

fn render_launch_modal(f: &mut Frame, app: &App, area: Rect) {
    let popup = centered_rect(64, 52, area);
    f.render_widget(Clear, popup);

    let form = &app.launch_form;
    let labels = [
        ("Starting URL   ", &form.url),
        ("Output Dir     ", &form.output_dir),
        ("Max Depth      ", &form.depth),
        ("Crawl Workers  ", &form.crawl_workers),
        ("DL Workers     ", &form.dl_workers),
    ];

    let mut lines = vec![
        Line::from(Span::styled(" Configure & Launch SPIDEX Crawl", Style::default().fg(CYAN).add_modifier(Modifier::BOLD))),
        Line::from(Span::styled(" Tab / ↑↓ to move fields · Enter to launch · Esc to cancel", Style::default().fg(MUTED))),
        Line::from(""),
    ];

    for (idx, (label, value)) in labels.iter().enumerate() {
        let focused = idx == form.focused;
        let marker = if focused { "▶ " } else { "  " };
        let val_style = if focused {
            Style::default().fg(BG_DARK).bg(CYAN).add_modifier(Modifier::BOLD)
        } else {
            Style::default().fg(TEXT)
        };
        let display = if focused {
            format!(" {value}▌ ")
        } else {
            format!(" {value} ")
        };
        lines.push(Line::from(vec![
            Span::styled(marker, Style::default().fg(CYAN)),
            Span::styled(format!("{label}: "), Style::default().fg(MUTED)),
            Span::styled(display, val_style),
        ]));
        lines.push(Line::from(""));
    }

    if let Some(err) = &form.error {
        lines.push(Line::from(Span::styled(format!("! {err}"), Style::default().fg(RED).add_modifier(Modifier::BOLD))));
    }

    let modal = Paragraph::new(lines).block(
        Block::default()
            .title(Span::styled(" Launch New Crawl ", Style::default().fg(CYAN).add_modifier(Modifier::BOLD)))
            .borders(Borders::ALL)
            .border_style(Style::default().fg(CYAN))
            .style(Style::default().bg(Color::Rgb(18, 24, 32))),
    );
    f.render_widget(modal, popup);
}

fn render_help_modal(f: &mut Frame, area: Rect) {
    let popup = centered_rect(58, 52, area);
    f.render_widget(Clear, popup);

    let lines = vec![
        Line::from(Span::styled("SPIDEX Ratatui Keyboard Shortcuts", Style::default().fg(CYAN).add_modifier(Modifier::BOLD))),
        Line::from(""),
        Line::from("  1 / 2 / 3       Switch between Dashboard, Downloads, and Logs"),
        Line::from("  Tab / Shift+Tab Cycle through tabs"),
        Line::from("  p               Pause or resume the running Go spidex engine"),
        Line::from("  + / =           Dynamically add +4 download workers"),
        Line::from("  n               Open New Crawl launcher modal"),
        Line::from("  j / k or ↑ / ↓  Scroll downloads table or activity log"),
        Line::from("  ? / Esc         Toggle or close this help overlay"),
        Line::from("  q / Ctrl+C      Send graceful stop to spidex and exit"),
    ];

    let modal = Paragraph::new(lines)
        .style(Style::default().fg(TEXT))
        .block(
            Block::default()
                .title(Span::styled(" Help ", Style::default().fg(PURPLE).add_modifier(Modifier::BOLD)))
                .borders(Borders::ALL)
                .border_style(Style::default().fg(PURPLE))
                .style(Style::default().bg(Color::Rgb(18, 24, 32))),
        );
    f.render_widget(modal, popup);
}

fn centered_rect(percent_x: u16, percent_y: u16, r: Rect) -> Rect {
    let v = Layout::default()
        .direction(Direction::Vertical)
        .constraints([
            Constraint::Percentage((100 - percent_y) / 2),
            Constraint::Percentage(percent_y),
            Constraint::Percentage((100 - percent_y) / 2),
        ])
        .split(r);
    Layout::default()
        .direction(Direction::Horizontal)
        .constraints([
            Constraint::Percentage((100 - percent_x) / 2),
            Constraint::Percentage(percent_x),
            Constraint::Percentage((100 - percent_x) / 2),
        ])
        .split(v[1])[1]
}

fn ratio(num: usize, den: usize) -> f64 {
    if den == 0 {
        0.0
    } else {
        (num as f64 / den as f64).clamp(0.0, 1.0)
    }
}
