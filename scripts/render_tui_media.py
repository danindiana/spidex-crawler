#!/usr/bin/env python3
"""Render Ratatui TestBackend JSON frames into crisp terminal PNGs and an animated GIF."""

import json
import os
import subprocess
import sys
import tempfile
from PIL import Image, ImageDraw, ImageFont

FONT_REGULAR = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf"
FONT_BOLD = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono-Bold.ttf"

BG_OUTER = (7, 10, 15)
BG_WINDOW = (13, 17, 23)
BG_TITLEBAR = (22, 27, 34)
BORDER_WIN = (48, 54, 61)


def render_frame(frame, font_reg, font_bold, font_title, cell_w, cell_h):
    cols = frame["width"]
    rows = frame["height"]

    pad_outer = 18
    pad_inner_x = 14
    pad_inner_y = 10
    title_h = 34

    term_w = cols * cell_w
    term_h = rows * cell_h
    win_w = term_w + pad_inner_x * 2
    win_h = title_h + term_h + pad_inner_y * 2
    img_w = win_w + pad_outer * 2
    img_h = win_h + pad_outer * 2

    img = Image.new("RGB", (img_w, img_h), BG_OUTER)
    draw = ImageDraw.Draw(img)

    # Rounded terminal window frame
    x0, y0 = pad_outer, pad_outer
    x1, y1 = x0 + win_w, y0 + win_h
    draw.rounded_rectangle([x0, y0, x1, y1], radius=12, fill=BG_WINDOW, outline=BORDER_WIN, width=2)

    # Titlebar background (rounded top + flat bottom seam)
    draw.rounded_rectangle([x0 + 1, y0 + 1, x1 - 1, y0 + title_h], radius=11, fill=BG_TITLEBAR)
    draw.rectangle([x0 + 1, y0 + title_h - 10, x1 - 1, y0 + title_h], fill=BG_TITLEBAR)
    draw.line([(x0 + 1, y0 + title_h), (x1 - 1, y0 + title_h)], fill=BORDER_WIN, width=1)

    # macOS/Linux window control dots
    dot_y = y0 + title_h // 2
    for idx, color in enumerate([(248, 81, 73), (245, 158, 11), (63, 185, 80)]):
        cx = x0 + 20 + idx * 20
        draw.ellipse([cx - 6, dot_y - 6, cx + 6, dot_y + 6], fill=color)

    # Centered window title
    title_text = "spidex-tui — Ratatui Terminal Dashboard (Go + Rust)"
    tb = draw.textbbox((0, 0), title_text, font=font_title)
    tw = tb[2] - tb[0]
    th = tb[3] - tb[1]
    draw.text((x0 + (win_w - tw) // 2, y0 + (title_h - th) // 2 - 1), title_text, fill=(139, 148, 158), font=font_title)

    # Draw terminal cells
    ox = x0 + pad_inner_x
    oy = y0 + title_h + pad_inner_y

    for r_idx, row in enumerate(frame["cells"]):
        py = oy + r_idx * cell_h
        for c_idx, cell in enumerate(row):
            px = ox + c_idx * cell_w
            bg = tuple(cell["bg"])
            fg = tuple(cell["fg"])
            if bg != BG_WINDOW:
                draw.rectangle([px, py, px + cell_w, py + cell_h], fill=bg)
            sym = cell["s"]
            if sym and sym != " ":
                fnt = font_bold if cell["bold"] else font_reg
                draw.text((px, py - 1), sym, fill=fg, font=fnt)
            if cell["underline"]:
                draw.line([(px, py + cell_h - 2), (px + cell_w, py + cell_h - 2)], fill=fg, width=1)

    return img


def main():
    if len(sys.argv) < 3:
        print("Usage: render_tui_media.py <frames.json> <output_dir>")
        sys.exit(1)

    frames_json = sys.argv[1]
    out_dir = sys.argv[2]
    os.makedirs(out_dir, exist_ok=True)

    with open(frames_json, "r", encoding="utf-8") as fh:
        frames = json.load(fh)

    font_size = 15
    font_reg = ImageFont.truetype(FONT_REGULAR, font_size)
    font_bold = ImageFont.truetype(FONT_BOLD, font_size)
    font_title = ImageFont.truetype(FONT_BOLD, 13)

    # Measure exact monospace cell dimensions
    bbox = font_reg.getbbox("M")
    cell_w = max(9, int(round(font_reg.getlength("M"))))
    cell_h = max(19, (bbox[3] - bbox[1]) + 6)

    static_names = {"tui_dashboard", "tui_downloads", "tui_logs", "tui_launch_modal"}

    with tempfile.TemporaryDirectory() as tmpdir:
        concat_lines = []
        for idx, frame in enumerate(frames):
            img = render_frame(frame, font_reg, font_bold, font_title, cell_w, cell_h)
            seq_path = os.path.join(tmpdir, f"frame_{idx:03d}.png")
            img.save(seq_path, "PNG", optimize=True)

            dur_sec = max(0.05, frame.get("duration_ms", 200) / 1000.0)
            concat_lines.append(f"file '{seq_path}'\nduration {dur_sec:.3f}\n")

            if frame["name"] in static_names:
                dst = os.path.join(out_dir, f"{frame['name']}.png")
                img.save(dst, "PNG", optimize=True)
                print(f"Saved static screenshot: {dst} ({img.width}x{img.height})")

        # ffmpeg concat demuxer requires repeating the final file without duration
        last_path = os.path.join(tmpdir, f"frame_{len(frames)-1:03d}.png")
        concat_lines.append(f"file '{last_path}'\n")
        concat_file = os.path.join(tmpdir, "frames.txt")
        with open(concat_file, "w", encoding="utf-8") as cf:
            cf.writelines(concat_lines)

        palette_path = os.path.join(tmpdir, "palette.png")
        gif_path = os.path.join(out_dir, "tui_demo.gif")

        # Two-pass ffmpeg palettegen/paletteuse for crisp, compact, zero-banding GIF
        subprocess.check_call([
            "ffmpeg", "-y", "-v", "error",
            "-f", "concat", "-safe", "0", "-i", concat_file,
            "-vf", "scale=1060:-1:flags=lanczos,palettegen=max_colors=128:stats_mode=diff",
            palette_path,
        ])
        subprocess.check_call([
            "ffmpeg", "-y", "-v", "error",
            "-f", "concat", "-safe", "0", "-i", concat_file,
            "-i", palette_path,
            "-lavfi", "scale=1060:-1:flags=lanczos[x];[x][1:v]paletteuse=dither=bayer:bayer_scale=3:diff_mode=rectangle",
            "-loop", "0",
            gif_path,
        ])
        sz_kb = os.path.getsize(gif_path) / 1024.0
        print(f"Saved animated GIF: {gif_path} ({sz_kb:.1f} KB, {len(frames)} frames)")


if __name__ == "__main__":
    main()
