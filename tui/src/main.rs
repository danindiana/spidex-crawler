mod app;
mod protocol;
mod ui;

use std::env;
use std::io::{self, BufRead, BufReader, Write};
use std::path::PathBuf;
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{self, Receiver};
use std::thread;
use std::time::{Duration, Instant};

use crossterm::event::{self, Event, KeyCode, KeyEventKind, KeyModifiers};
use ratatui::DefaultTerminal;

use crate::app::{ActiveTab, App, EventLevel, RunState};
use crate::protocol::{BackendMsg, StreamEvent};

struct SpidexProcess {
    child: Child,
    stdin: Option<ChildStdin>,
    rx: Receiver<BackendMsg>,
}

impl SpidexProcess {
    fn spawn(bin: &str, passthrough_args: &[String]) -> io::Result<Self> {
        let mut cmd = Command::new(bin);
        cmd.arg("-json-stream");
        cmd.args(passthrough_args);
        cmd.stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());

        let mut child = cmd.spawn()?;
        let stdin = child.stdin.take();
        let stdout = child.stdout.take();
        let stderr = child.stderr.take();

        let (tx, rx) = mpsc::channel::<BackendMsg>();

        if let Some(out) = stdout {
            let tx_out = tx.clone();
            thread::spawn(move || {
                let reader = BufReader::new(out);
                for line in reader.lines().map_while(Result::ok) {
                    let trimmed = line.trim();
                    if trimmed.is_empty() {
                        continue;
                    }
                    if let Ok(ev) = serde_json::from_str::<StreamEvent>(trimmed) {
                        if tx_out.send(BackendMsg::Event(ev)).is_err() {
                            break;
                        }
                    }
                }
            });
        }

        if let Some(err) = stderr {
            let tx_err = tx.clone();
            thread::spawn(move || {
                let reader = BufReader::new(err);
                for line in reader.lines().map_while(Result::ok) {
                    let trimmed = line.trim();
                    if !trimmed.is_empty() && tx_err.send(BackendMsg::Stderr(trimmed.to_string())).is_err() {
                        break;
                    }
                }
            });
        }

        Ok(Self { child, stdin, rx })
    }

    fn send_command(&mut self, cmd: &str) {
        if let Some(stdin) = self.stdin.as_mut() {
            let _ = writeln!(stdin, "{cmd}");
            let _ = stdin.flush();
        }
    }

    fn poll_exit(&mut self) -> Option<Option<i32>> {
        match self.child.try_wait() {
            Ok(Some(status)) => Some(status.code()),
            _ => None,
        }
    }

    fn shutdown(&mut self) {
        self.send_command("stop");
        self.stdin.take();
        let deadline = Instant::now() + Duration::from_secs(3);
        while Instant::now() < deadline {
            if let Ok(Some(_)) = self.child.try_wait() {
                return;
            }
            thread::sleep(Duration::from_millis(50));
        }
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn resolve_spidex_binary(explicit: Option<String>) -> String {
    if let Some(path) = explicit {
        return path;
    }
    let candidates = [
        "./spidex",
        "../spidex",
        "./dist/spidex-linux-amd64",
        "../dist/spidex-linux-amd64",
    ];
    for c in candidates {
        let p = PathBuf::from(c);
        if p.is_file() {
            return c.to_string();
        }
    }
    "spidex".to_string()
}

struct CliOpts {
    spidex_bin: Option<String>,
    demo: bool,
    passthrough: Vec<String>,
    has_url: bool,
    url_hint: String,
}

fn parse_args() -> CliOpts {
    let mut spidex_bin = None;
    let mut demo = false;
    let mut passthrough = Vec::new();
    let mut has_url = false;
    let mut url_hint = String::new();

    let mut args = env::args().skip(1);
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "--demo" => demo = true,
            "--spidex-bin" => {
                spidex_bin = args.next();
            }
            "-h" | "--help" => {
                println!(
                    "spidex-tui v{} — Ratatui terminal dashboard for SPIDEX\n\n\
                     USAGE:\n  spidex-tui [--demo] [--spidex-bin PATH] [SPIDEX FLAGS...]\n\n\
                     OPTIONS:\n  --demo               Run animated local telemetry demo\n  \
                     --spidex-bin PATH    Path to the Go spidex binary\n\n\
                     EXAMPLES:\n  spidex-tui --demo\n  spidex-tui -url https://example.edu -out ./pdfs -depth 4",
                    env!("CARGO_PKG_VERSION")
                );
                std::process::exit(0);
            }
            "-url" | "--url" => {
                has_url = true;
                passthrough.push("-url".into());
                if let Some(v) = args.next() {
                    url_hint = v.clone();
                    passthrough.push(v);
                }
            }
            _ => {
                if let Some(v) = arg.strip_prefix("-url=").or_else(|| arg.strip_prefix("--url=")) {
                    has_url = true;
                    url_hint = v.to_string();
                }
                passthrough.push(arg);
            }
        }
    }

    CliOpts {
        spidex_bin,
        demo,
        passthrough,
        has_url,
        url_hint,
    }
}

fn run_tui(
    mut terminal: DefaultTerminal,
    mut app: App,
    spidex_bin: String,
    mut proc_handle: Option<SpidexProcess>,
) -> io::Result<()> {
    let tick_rate = Duration::from_millis(250);
    let mut last_tick = Instant::now();

    loop {
        // Drain backend messages
        if let Some(proc) = proc_handle.as_mut() {
            while let Ok(msg) = proc.rx.try_recv() {
                match msg {
                    BackendMsg::Event(ev) => app.apply_event(ev),
                    BackendMsg::Stderr(line) => app.push_event("ERR ", EventLevel::Error, line),
                }
            }
            if let Some(code) = proc.poll_exit() {
                if app.state != RunState::Finished {
                    app.state = RunState::Finished;
                    app.push_event("EXIT", EventLevel::Info, format!("spidex exited ({code:?})"));
                }
            }
        }

        terminal.draw(|f| ui::render(f, &app))?;

        let timeout = tick_rate.saturating_sub(last_tick.elapsed());
        if event::poll(timeout)? {
            if let Event::Key(key) = event::read()? {
                if key.kind != KeyEventKind::Press {
                    continue;
                }

                // Ctrl-C always exits cleanly
                if key.modifiers.contains(KeyModifiers::CONTROL) && key.code == KeyCode::Char('c') {
                    break;
                }

                if app.show_launch {
                    match key.code {
                        KeyCode::Esc => {
                            app.show_launch = false;
                            app.launch_form.error = None;
                        }
                        KeyCode::Tab | KeyCode::Down => app.launch_form.next_field(),
                        KeyCode::BackTab | KeyCode::Up => app.launch_form.prev_field(),
                        KeyCode::Backspace => {
                            app.launch_form.active_field_mut().pop();
                        }
                        KeyCode::Char(c) => {
                            app.launch_form.active_field_mut().push(c);
                        }
                        KeyCode::Enter => match app.launch_form.build_spidex_args() {
                            Ok(args) => {
                                if let Some(mut old) = proc_handle.take() {
                                    old.shutdown();
                                }
                                let url_hint = app.launch_form.url.clone();
                                match SpidexProcess::spawn(&spidex_bin, &args) {
                                    Ok(new_proc) => {
                                        app.show_launch = false;
                                        app.launch_form.error = None;
                                        app.reset_for_new_crawl(&url_hint);
                                        proc_handle = Some(new_proc);
                                    }
                                    Err(e) => {
                                        app.launch_form.error = Some(format!(
                                            "Failed to spawn '{spidex_bin}': {e} (build spidex or pass --spidex-bin)"
                                        ));
                                    }
                                }
                            }
                            Err(msg) => app.launch_form.error = Some(msg),
                        },
                        _ => {}
                    }
                    continue;
                }

                if app.show_help {
                    if matches!(key.code, KeyCode::Esc | KeyCode::Char('?') | KeyCode::Char('q')) {
                        app.show_help = false;
                    }
                    continue;
                }

                match key.code {
                    KeyCode::Char('q') => break,
                    KeyCode::Char('?') => app.show_help = !app.show_help,
                    KeyCode::Char('1') => app.tab = ActiveTab::Dashboard,
                    KeyCode::Char('2') => app.tab = ActiveTab::Downloads,
                    KeyCode::Char('3') => app.tab = ActiveTab::Logs,
                    KeyCode::Tab => app.tab = app.tab.next(),
                    KeyCode::BackTab => app.tab = app.tab.prev(),
                    KeyCode::Char('n') => {
                        app.show_launch = true;
                        app.launch_form.error = None;
                    }
                    KeyCode::Char('p') => {
                        if let Some(proc) = proc_handle.as_mut() {
                            if app.state == RunState::Paused {
                                proc.send_command("resume");
                            } else if app.state == RunState::Running {
                                proc.send_command("pause");
                            }
                        } else if app.state == RunState::Demo {
                            app.state = RunState::Paused;
                            app.push_event("CTRL", EventLevel::Info, "Demo paused");
                        } else if app.state == RunState::Paused && app.demo_tick > 0 {
                            app.state = RunState::Demo;
                            app.push_event("CTRL", EventLevel::Info, "Demo resumed");
                        }
                    }
                    KeyCode::Char('+') | KeyCode::Char('=') => {
                        if let Some(proc) = proc_handle.as_mut() {
                            proc.send_command("scale +4");
                        } else if app.state == RunState::Demo {
                            app.push_event("SCAL", EventLevel::Info, "Demo manual scale +4 workers");
                        }
                    }
                    KeyCode::Down | KeyCode::Char('j') => match app.tab {
                        ActiveTab::Downloads => {
                            if app.dl_scroll + 1 < app.downloads.len() {
                                app.dl_scroll += 1;
                            }
                        }
                        ActiveTab::Logs => {
                            if app.log_scroll + 1 < app.events.len() {
                                app.log_scroll += 1;
                            }
                        }
                        ActiveTab::Dashboard => {}
                    },
                    KeyCode::Up | KeyCode::Char('k') => match app.tab {
                        ActiveTab::Downloads => app.dl_scroll = app.dl_scroll.saturating_sub(1),
                        ActiveTab::Logs => app.log_scroll = app.log_scroll.saturating_sub(1),
                        ActiveTab::Dashboard => {}
                    },
                    _ => {}
                }
            }
        }

        if last_tick.elapsed() >= tick_rate {
            app.tick_demo();
            last_tick = Instant::now();
        }
    }

    if let Some(mut proc) = proc_handle {
        proc.shutdown();
    }
    Ok(())
}

fn main() -> io::Result<()> {
    let opts = parse_args();
    let spidex_bin = resolve_spidex_binary(opts.spidex_bin);
    let mut app = App::new(opts.demo);
    let mut proc_handle = None;

    if !opts.demo {
        if opts.has_url {
            match SpidexProcess::spawn(&spidex_bin, &opts.passthrough) {
                Ok(p) => {
                    app.reset_for_new_crawl(&opts.url_hint);
                    proc_handle = Some(p);
                }
                Err(e) => {
                    app.push_event(
                        "ERR ",
                        EventLevel::Error,
                        format!("Could not spawn '{spidex_bin}': {e} — press 'n' to retry or run with --demo"),
                    );
                }
            }
        } else {
            app.show_launch = true;
        }
    }

    let terminal = ratatui::init();
    let result = run_tui(terminal, app, spidex_bin, proc_handle);
    ratatui::restore();
    result
}

#[cfg(test)]
mod tests {
    use super::*;
    use ratatui::backend::TestBackend;
    use ratatui::Terminal;

    #[test]
    fn parses_ndjson_events_and_updates_state() {
        let mut app = App::new(false);
        let banner = r#"{"type":"banner","ts":"2026-11-30T17:00:00Z","version":"1.1.0","start_url":"https://example.edu","output_dir":"pdfs","max_depth":4,"crawl_workers":8,"max_dl_workers":32,"bloom_cap":1000000,"bloom_bytes":1250000}"#;
        let ev: StreamEvent = serde_json::from_str(banner).unwrap();
        app.apply_event(ev);
        assert_eq!(app.state, RunState::Running);
        assert_eq!(app.start_url, "https://example.edu");

        let dl = r#"{"type":"download","ts":"2026-11-30T17:00:02Z","file":"paper.pdf","url":"https://example.edu/paper.pdf","bytes":4096}"#;
        app.apply_event(serde_json::from_str(dl).unwrap());
        assert_eq!(app.downloads.len(), 1);
        assert_eq!(app.downloads[0].file, "paper.pdf");

        let ctrl = r#"{"type":"control","ts":"2026-11-30T17:00:03Z","message":"paused"}"#;
        app.apply_event(serde_json::from_str(ctrl).unwrap());
        assert_eq!(app.state, RunState::Paused);
    }

    #[test]
    fn renders_all_tabs_and_modals_with_test_backend() {
        let backend = TestBackend::new(120, 36);
        let mut terminal = Terminal::new(backend).unwrap();
        let mut app = App::new(true);
        for _ in 0..10 {
            app.tick_demo();
        }

        for tab in [ActiveTab::Dashboard, ActiveTab::Downloads, ActiveTab::Logs] {
            app.tab = tab;
            terminal.draw(|f| ui::render(f, &app)).unwrap();
        }

        app.show_help = true;
        terminal.draw(|f| ui::render(f, &app)).unwrap();

        app.show_help = false;
        app.show_launch = true;
        terminal.draw(|f| ui::render(f, &app)).unwrap();
    }
}
