//! Renders a scripted sequence of real Ratatui frames via TestBackend and dumps
//! each cell's glyph, RGB foreground/background, and modifiers as JSON for
//! pixel-accurate PNG screenshots and animated GIF generation.

use std::env;
use std::fs;
use std::path::PathBuf;

use ratatui::backend::TestBackend;
use ratatui::style::{Color, Modifier};
use ratatui::Terminal;
use serde::Serialize;

use spidex_tui::app::{ActiveTab, App, EventLevel};
use spidex_tui::ui;

#[derive(Serialize)]
struct FrameDump {
    name: String,
    width: u16,
    height: u16,
    duration_ms: u32,
    cells: Vec<Vec<CellDump>>,
}

#[derive(Serialize)]
struct CellDump {
    s: String,
    fg: [u8; 3],
    bg: [u8; 3],
    bold: bool,
    underline: bool,
}

fn color_to_rgb(c: Color, default: [u8; 3]) -> [u8; 3] {
    match c {
        Color::Rgb(r, g, b) => [r, g, b],
        Color::Black => [13, 17, 23],
        Color::White => [230, 237, 243],
        Color::Gray => [139, 148, 158],
        Color::DarkGray => [48, 54, 61],
        Color::Cyan => [0, 173, 216],
        Color::LightCyan => [56, 189, 248],
        Color::Green => [63, 185, 80],
        Color::Yellow => [245, 158, 11],
        Color::Red => [248, 81, 73],
        Color::Magenta => [210, 168, 255],
        Color::Blue => [88, 166, 255],
        _ => default,
    }
}

fn capture(
    terminal: &mut Terminal<TestBackend>,
    app: &App,
    name: &str,
    duration_ms: u32,
) -> FrameDump {
    terminal.draw(|f| ui::render(f, app)).unwrap();
    let buf = terminal.backend().buffer();
    let area = buf.area;
    let mut rows = Vec::with_capacity(area.height as usize);
    for y in 0..area.height {
        let mut cols = Vec::with_capacity(area.width as usize);
        for x in 0..area.width {
            let cell = &buf[(x, y)];
            let fg = color_to_rgb(cell.fg, [230, 237, 243]);
            let bg = color_to_rgb(cell.bg, [13, 17, 23]);
            cols.push(CellDump {
                s: cell.symbol().to_string(),
                fg,
                bg,
                bold: cell.modifier.contains(Modifier::BOLD),
                underline: cell.modifier.contains(Modifier::UNDERLINED),
            });
        }
        rows.push(cols);
    }
    FrameDump {
        name: name.to_string(),
        width: area.width,
        height: area.height,
        duration_ms,
        cells: rows,
    }
}

fn main() {
    let out_dir = PathBuf::from(
        env::args()
            .nth(1)
            .unwrap_or_else(|| "../docs/screenshots/frames".to_string()),
    );
    fs::create_dir_all(&out_dir).unwrap();

    let backend = TestBackend::new(124, 34);
    let mut terminal = Terminal::new(backend).unwrap();
    let mut app = App::new(true);

    // Pre-warm sparklines a little so frame 0 already looks alive.
    for _ in 0..8 {
        app.tick_demo();
    }

    let mut frames: Vec<FrameDump> = Vec::new();

    // 1. Live Dashboard animation (20 frames)
    for i in 0..20 {
        app.tick_demo();
        let name = if i == 19 {
            "tui_dashboard".to_string()
        } else {
            format!("anim_{:02}", frames.len())
        };
        frames.push(capture(&mut terminal, &app, &name, 180));
    }

    // 2. Switch to Downloads tab & scroll (7 frames)
    app.tab = ActiveTab::Downloads;
    for i in 0..7 {
        app.tick_demo();
        if i >= 2 && app.dl_scroll + 1 < app.downloads.len() {
            app.dl_scroll += 1;
        }
        let name = if i == 1 {
            "tui_downloads".to_string()
        } else {
            format!("anim_{:02}", frames.len())
        };
        frames.push(capture(&mut terminal, &app, &name, 260));
    }

    // 3. Switch to Logs & Session Info tab (6 frames)
    app.tab = ActiveTab::Logs;
    for i in 0..6 {
        app.tick_demo();
        let name = if i == 2 {
            "tui_logs".to_string()
        } else {
            format!("anim_{:02}", frames.len())
        };
        frames.push(capture(&mut terminal, &app, &name, 260));
    }

    // 4. Back to Dashboard + open Launch New Crawl modal (6 frames)
    app.tab = ActiveTab::Dashboard;
    app.show_launch = true;
    app.launch_form.url = "https://arxiv.org/list/cs.DC/recent".into();
    app.launch_form.output_dir = "./arxiv_pdfs".into();
    app.launch_form.depth = "4".into();
    app.launch_form.crawl_workers = "16".into();
    app.launch_form.dl_workers = "24".into();
    for i in 0..6 {
        app.launch_form.focused = i % 5;
        let name = if i == 0 {
            "tui_launch_modal".to_string()
        } else {
            format!("anim_{:02}", frames.len())
        };
        frames.push(capture(&mut terminal, &app, &name, 320));
    }

    // 5. Open Help overlay briefly, then return to live Dashboard (5 frames)
    app.show_launch = false;
    app.show_help = true;
    frames.push(capture(&mut terminal, &app, &format!("anim_{:02}", frames.len()), 700));
    frames.push(capture(&mut terminal, &app, &format!("anim_{:02}", frames.len()), 700));

    app.show_help = false;
    app.push_event("CTRL", EventLevel::Info, "Scaled +4 download workers via [+] hotkey");
    for _ in 0..4 {
        app.tick_demo();
        frames.push(capture(&mut terminal, &app, &format!("anim_{:02}", frames.len()), 220));
    }

    let json_path = out_dir.join("frames.json");
    let data = serde_json::to_string(&frames).unwrap();
    fs::write(&json_path, data).unwrap();
    println!("Captured {} Ratatui frames -> {}", frames.len(), json_path.display());
}
