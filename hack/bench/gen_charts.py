#!/usr/bin/env python3
"""Generate publication-ready SVG benchmark charts from orca-bench JSON outputs.

Uses Python standard library only so charts can be regenerated anywhere without
third-party plotting packages.
"""

from __future__ import annotations

import argparse
import json
from dataclasses import dataclass
from pathlib import Path
from typing import Callable, Iterable
from xml.sax.saxutils import escape

FONT = "-apple-system, BlinkMacSystemFont, 'Segoe UI', Inter, Roboto, Helvetica, Arial, sans-serif"

COLOR_V0190 = "#dc2626"   # red-600
COLOR_HARD = "#d97706"    # amber-600
COLOR_TUNED = "#0284c7"   # sky-600
COLOR_SLATE = "#0f172a"   # slate-900
COLOR_MUTED = "#475569"   # slate-600
COLOR_GRID = "#e2e8f0"    # slate-200
COLOR_AXIS = "#94a3b8"    # slate-400
COLOR_SLA = "#ef4444"     # red-500
COLOR_PG_ALT = "#0d9488"  # teal-600


@dataclass
class Box:
    x: float
    y: float
    w: float
    h: float


class SVGBuilder:
    def __init__(self, width: int, height: int) -> None:
        self.width = width
        self.height = height
        self.parts: list[str] = []

    def raw(self, el: str) -> None:
        self.parts.append(el)

    def rect(
        self,
        x: float,
        y: float,
        w: float,
        h: float,
        *,
        fill: str = "none",
        stroke: str = "none",
        stroke_width: float = 1,
        rx: float = 0,
        opacity: float | None = None,
    ) -> None:
        attrs = [
            f'x="{x:.1f}"',
            f'y="{y:.1f}"',
            f'width="{w:.1f}"',
            f'height="{h:.1f}"',
            f'fill="{fill}"',
        ]
        if stroke != "none":
            attrs.append(f'stroke="{stroke}" stroke-width="{stroke_width:.1f}"')
        if rx > 0:
            attrs.append(f'rx="{rx:.1f}"')
        if opacity is not None:
            attrs.append(f'fill-opacity="{opacity:.2f}"')
        self.parts.append(f"<rect {' '.join(attrs)} />")

    def line(
        self,
        x1: float,
        y1: float,
        x2: float,
        y2: float,
        *,
        stroke: str,
        stroke_width: float = 1.5,
        dash: str = "",
    ) -> None:
        d = f' stroke-dasharray="{dash}"' if dash else ""
        self.parts.append(
            f'<line x1="{x1:.1f}" y1="{y1:.1f}" x2="{x2:.1f}" y2="{y2:.1f}" '
            f'stroke="{stroke}" stroke-width="{stroke_width:.1f}"{d} />'
        )

    def polyline(
        self,
        pts: list[tuple[float, float]],
        *,
        stroke: str,
        stroke_width: float = 2.5,
        dash: str = "",
    ) -> None:
        if len(pts) < 2:
            return
        pt_str = " ".join(f"{x:.1f},{y:.1f}" for x, y in pts)
        d = f' stroke-dasharray="{dash}"' if dash else ""
        self.parts.append(
            f'<polyline fill="none" stroke="{stroke}" stroke-width="{stroke_width:.1f}" '
            f'stroke-linecap="round" stroke-linejoin="round"{d} points="{pt_str}" />'
        )

    def circle(
        self,
        cx: float,
        cy: float,
        r: float,
        *,
        fill: str,
        stroke: str = "#ffffff",
        stroke_width: float = 1.5,
    ) -> None:
        self.parts.append(
            f'<circle cx="{cx:.1f}" cy="{cy:.1f}" r="{r:.1f}" '
            f'fill="{fill}" stroke="{stroke}" stroke-width="{stroke_width:.1f}" />'
        )

    def text(
        self,
        x: float,
        y: float,
        content: str,
        *,
        size: float = 12,
        weight: str = "400",
        fill: str = COLOR_SLATE,
        anchor: str = "start",
        rotate: float | None = None,
    ) -> None:
        rot = f' transform="rotate({rotate:.1f} {x:.1f} {y:.1f})"' if rotate is not None else ""
        self.parts.append(
            f'<text x="{x:.1f}" y="{y:.1f}" font-family="{FONT}" font-size="{size:.1f}" '
            f'font-weight="{weight}" fill="{fill}" text-anchor="{anchor}"{rot}>'
            f"{escape(content)}</text>"
        )

    def render(self) -> str:
        body = "\n  ".join(self.parts)
        return (
            f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {self.width} {self.height}" '
            f'width="{self.width}" height="{self.height}" role="img">\n'
            f"  {body}\n"
            f"</svg>\n"
        )


def start_card(width: int, height: int, title: str, subtitle: str) -> SVGBuilder:
    svg = SVGBuilder(width, height)
    svg.rect(0.5, 0.5, width - 1, height - 1, fill="#ffffff", stroke="#cbd5e1", stroke_width=1, rx=12)
    svg.text(28, 34, title, size=18, weight="700", fill=COLOR_SLATE)
    svg.text(28, 54, subtitle, size=12, weight="400", fill=COLOR_MUTED)
    return svg


def draw_legend(
    svg: SVGBuilder,
    x: float,
    y: float,
    items: list[tuple[str, str, str]],  # (label, color, kind: "line" | "bar" | "dash")
) -> None:
    cx = x
    for label, color, kind in items:
        if kind == "line":
            svg.line(cx, y - 4, cx + 22, y - 4, stroke=color, stroke_width=2.8)
            svg.circle(cx + 11, y - 4, 4, fill=color)
            cx += 28
        elif kind == "dash":
            svg.line(cx, y - 4, cx + 22, y - 4, stroke=color, stroke_width=2.0, dash="5 3")
            cx += 28
        else:
            svg.rect(cx, y - 10, 14, 12, fill=color, rx=2.5)
            cx += 20
        svg.text(cx, y, label, size=12, weight="500", fill=COLOR_SLATE)
        cx += len(label) * 6.9 + 20


def draw_grid(
    svg: SVGBuilder,
    box: Box,
    y_max: float,
    y_ticks: Iterable[float],
    y_fmt: Callable[[float], str],
    y_label: str,
) -> None:
    for tick in y_ticks:
        py = box.y + box.h - (tick / y_max) * box.h
        svg.line(box.x, py, box.x + box.w, py, stroke=COLOR_GRID, stroke_width=1)
        svg.text(box.x - 8, py + 4, y_fmt(tick), size=11, fill=COLOR_MUTED, anchor="end")
    svg.line(box.x, box.y + box.h, box.x + box.w, box.y + box.h, stroke=COLOR_AXIS, stroke_width=1.4)
    svg.line(box.x, box.y, box.x, box.y + box.h, stroke=COLOR_AXIS, stroke_width=1.4)
    svg.text(
        box.x - 52,
        box.y + box.h / 2,
        y_label,
        size=11.5,
        weight="600",
        fill=COLOR_MUTED,
        anchor="middle",
        rotate=-90,
    )


def round_half_up_int(v: float) -> int:
    return int(v + 0.5)


def map_x_cat(box: Box, idx: int, n: int) -> float:
    if n <= 1:
        return box.x + box.w / 2
    pad = 32.0
    usable = box.w - 2 * pad
    return box.x + pad + (idx / (n - 1)) * usable


def map_y(box: Box, val: float, y_max: float) -> float:
    return box.y + box.h - (val / y_max) * box.h


def build_s1_concurrency_chart(v0190: dict, hard: dict, tuned: dict) -> str:
    svg = start_card(
        1120,
        460,
        "Suite S1: Chat Turn Step-Load Concurrency Ramp (10 turns/session)",
        "Comparing v0.19.0 (etcd CRDs), 5877ed2b (25 PG conns), and 6bcbf8cf-45conn (45 PG conns + single-CTE ExecutionStore)",
    )
    draw_legend(
        svg,
        28,
        78,
        [
            ("v0.19.0 (etcd CRDs)", COLOR_V0190, "line"),
            ("5877ed2b (25 PG conns)", COLOR_HARD, "line"),
            ("6bcbf8cf-45conn (45 PG conns + 1-CTE)", COLOR_TUNED, "line"),
            ("p99 SLA threshold (2,000 ms)", COLOR_SLA, "dash"),
        ],
    )

    concs = [20, 50, 100, 200, 400]
    by_c = lambda rep: {s["concurrency"]: s for s in rep["s1Steps"]}
    m_v0, m_h, m_t = by_c(v0190), by_c(hard), by_c(tuned)

    # Left panel: Throughput (rps)
    left = Box(84, 118, 456, 280)
    svg.text(left.x + left.w / 2, left.y - 12, "Sustained Throughput (turns/sec — higher is better)", size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
    draw_grid(svg, left, 600, [0, 150, 300, 450, 600], lambda v: f"{int(v)}", "Throughput (turns/s)")
    for i, c in enumerate(concs):
        px = map_x_cat(left, i, len(concs))
        svg.text(px, left.y + left.h + 20, f"c={c}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(left.x + left.w / 2, left.y + left.h + 42, "Concurrent Sessions (×10 turns each)", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    pts_v0 = [(map_x_cat(left, i, len(concs)), map_y(left, m_v0[c]["stats"]["rps"], 600)) for i, c in enumerate(concs) if c in m_v0]
    pts_h = [(map_x_cat(left, i, len(concs)), map_y(left, m_h[c]["stats"]["rps"], 600)) for i, c in enumerate(concs) if c in m_h]
    pts_t = [(map_x_cat(left, i, len(concs)), map_y(left, m_t[c]["stats"]["rps"], 600)) for i, c in enumerate(concs) if c in m_t]

    svg.polyline(pts_v0, stroke=COLOR_V0190, stroke_width=2.6)
    svg.polyline(pts_h, stroke=COLOR_HARD, stroke_width=2.6)
    svg.polyline(pts_t, stroke=COLOR_TUNED, stroke_width=3.0)

    # Explicit non-overlapping point labels for Left panel
    offsets_v0_left = {20: (8, -10), 50: (-6, 17), 100: (0, 17), 200: (6, 17)}
    offsets_h_left = {20: (-4, 18), 50: (0, 17), 100: (0, 17), 200: (0, 17), 400: (0, 17)}
    offsets_t_left = {20: (16, 4), 50: (0, -11), 100: (0, -11), 200: (0, -11), 400: (0, -11)}

    for i, c in enumerate(concs):
        px = map_x_cat(left, i, len(concs))
        if c in m_v0:
            val = m_v0[c]["stats"]["rps"]
            py = map_y(left, val, 600)
            svg.circle(px, py, 4.5, fill=COLOR_V0190)
            dx, dy = offsets_v0_left[c]
            lbl = f"{val:.0f} (TRIP)" if m_v0[c]["tripped"] else f"{val:.0f}"
            svg.text(px + dx, py + dy, lbl, size=10.5, weight="700" if m_v0[c]["tripped"] else "600", fill=COLOR_V0190, anchor="middle")
        if c in m_h:
            val = m_h[c]["stats"]["rps"]
            py = map_y(left, val, 600)
            svg.circle(px, py, 4.5, fill=COLOR_HARD)
            dx, dy = offsets_h_left[c]
            if c != 20:  # avoid crowding at c=20 (202 vs 211 vs 228); note 202 vs 211 separated if shifted
                svg.text(px + dx, py + dy, f"{val:.0f}", size=10.5, weight="600", fill=COLOR_HARD, anchor="middle")
            else:
                svg.text(px - 10, py + 22, f"{val:.0f}", size=10.5, weight="600", fill=COLOR_HARD, anchor="middle")
        if c in m_t:
            val = m_t[c]["stats"]["rps"]
            py = map_y(left, val, 600)
            svg.circle(px, py, 5.0, fill=COLOR_TUNED)
            dx, dy = offsets_t_left[c]
            svg.text(px + dx, py + dy, f"{val:.0f}", size=10.5, weight="700", fill=COLOR_TUNED, anchor="start" if c == 20 else "middle")

    # Right panel: p99 Latency (ms)
    right = Box(630, 118, 456, 280)
    svg.text(right.x + right.w / 2, right.y - 12, "Tail p99 Latency (ms — lower is better)", size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
    y_max_lat = 4500.0
    draw_grid(svg, right, y_max_lat, [0, 1000, 2000, 3000, 4000], lambda v: f"{int(v):,}", "p99 Latency (ms)")
    for i, c in enumerate(concs):
        px = map_x_cat(right, i, len(concs))
        svg.text(px, right.y + right.h + 20, f"c={c}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(right.x + right.w / 2, right.y + right.h + 42, "Concurrent Sessions (×10 turns each)", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    sla_y = map_y(right, 2000, y_max_lat)
    svg.line(right.x, sla_y, right.x + right.w, sla_y, stroke=COLOR_SLA, stroke_width=1.8, dash="6 4")
    svg.text(right.x + 8, sla_y - 6, "2,000 ms p99 SLA", size=10.5, weight="700", fill=COLOR_SLA)

    pts_v0_r = [(map_x_cat(right, i, len(concs)), map_y(right, m_v0[c]["stats"]["p99Ms"], y_max_lat)) for i, c in enumerate(concs) if c in m_v0]
    pts_h_r = [(map_x_cat(right, i, len(concs)), map_y(right, m_h[c]["stats"]["p99Ms"], y_max_lat)) for i, c in enumerate(concs) if c in m_h]
    pts_t_r = [(map_x_cat(right, i, len(concs)), map_y(right, m_t[c]["stats"]["p99Ms"], y_max_lat)) for i, c in enumerate(concs) if c in m_t]

    svg.polyline(pts_v0_r, stroke=COLOR_V0190, stroke_width=2.6)
    svg.polyline(pts_h_r, stroke=COLOR_HARD, stroke_width=2.6)
    svg.polyline(pts_t_r, stroke=COLOR_TUNED, stroke_width=3.0)

    offsets_v0_r = {20: (-12, -10), 50: (-4, -11), 100: (-12, -8), 200: (-6, -12)}
    offsets_h_r = {20: (16, -2), 50: (-10, -8), 100: (14, -7), 200: (-12, 12), 400: (-10, -12)}
    offsets_t_r = {20: (14, -10), 50: (16, 4), 100: (12, 14), 200: (0, 17), 400: (2, 18)}

    for i, c in enumerate(concs):
        px = map_x_cat(right, i, len(concs))
        if c in m_v0:
            val = m_v0[c]["stats"]["p99Ms"]
            py = map_y(right, val, y_max_lat)
            svg.circle(px, py, 4.5, fill=COLOR_V0190)
            dx, dy = offsets_v0_r[c]
            lbl = f"{round_half_up_int(val):,}ms (TRIP)" if m_v0[c]["tripped"] else f"{round_half_up_int(val):,}"
            ly = min(py + dy, right.y + right.h - 6)
            svg.text(px + dx, ly, lbl, size=10, weight="700" if m_v0[c]["tripped"] else "600", fill=COLOR_V0190, anchor="end" if c == 100 else "middle")
        if c in m_h:
            val = m_h[c]["stats"]["p99Ms"]
            py = map_y(right, val, y_max_lat)
            svg.circle(px, py, 4.5, fill=COLOR_HARD)
            dx, dy = offsets_h_r[c]
            if c != 20:
                ly = min(py + dy, right.y + right.h - 6)
                anch = "end" if dx < 0 and c in (50, 200) else ("start" if dx > 8 else "middle")
                svg.text(px + dx, ly, f"{round_half_up_int(val):,}", size=10, weight="600", fill=COLOR_HARD, anchor=anch)
        if c in m_t:
            val = m_t[c]["stats"]["p99Ms"]
            py = map_y(right, val, y_max_lat)
            svg.circle(px, py, 5.0, fill=COLOR_TUNED)
            dx, dy = offsets_t_r[c]
            ly = min(py + dy, right.y + right.h - 6)
            svg.text(px + dx, ly, f"{round_half_up_int(val):,}", size=10.5, weight="700", fill=COLOR_TUNED, anchor="start" if dx > 8 else "middle")

    return svg.render()


def build_s1_etcd_crd_chart(v0190: dict, tuned: dict) -> str:
    svg = start_card(
        960,
        400,
        "Suite S1: Control-Plane Pressure — etcd AgentRun CRDs vs. PostgreSQL Runs",
        "v0.19.0 writes one AgentRun CRD to etcd per chat turn until hitting the 2,000-CRD cap; 6bcbf8cf-45conn writes 0 CRDs",
    )
    draw_legend(
        svg,
        28,
        78,
        [
            ("v0.19.0: AgentRun CRDs (etcd)", COLOR_V0190, "bar"),
            ("6bcbf8cf-45conn: PG runs (0 etcd CRDs)", COLOR_TUNED, "bar"),
            ("v0.19.0 cap (2,000 CRDs)", COLOR_SLA, "dash"),
        ],
    )

    box = Box(90, 112, 836, 224)
    y_max = 4500.0
    draw_grid(svg, box, y_max, [0, 1000, 2000, 3000, 4000], lambda v: f"{int(v):,}", "Objects Created per Step")

    cap_y = map_y(box, 2000, y_max)
    svg.line(box.x, cap_y, box.x + box.w, cap_y, stroke=COLOR_SLA, stroke_width=1.8, dash="6 4")
    svg.text(box.x + 10, cap_y - 6, "2,000 CRD safety cap", size=10.5, weight="700", fill=COLOR_SLA, anchor="start")

    concs = [20, 50, 100, 200, 400]
    m_v0 = {s["concurrency"]: s for s in v0190["s1Steps"]}
    m_t = {s["concurrency"]: s for s in tuned["s1Steps"]}

    group_w = box.w / len(concs)
    bar_w = 54.0
    gap = 10.0

    for i, c in enumerate(concs):
        cx = box.x + (i + 0.5) * group_w
        svg.text(cx, box.y + box.h + 20, f"c={c} ({c*10:,} turns)", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")

        # Bar 1: v0.19.0 etcd CRDs
        bx1 = cx - bar_w - gap / 2
        if c in m_v0:
            crds = m_v0[c]["crdsCreated"]
            bh1 = (crds / y_max) * box.h
            by1 = box.y + box.h - bh1
            svg.rect(bx1, by1, bar_w, bh1, fill=COLOR_V0190, rx=3)
            svg.text(bx1 + bar_w / 2, by1 - 6, f"{crds:,} CRDs", size=10.5, weight="700", fill=COLOR_V0190, anchor="middle")
        else:
            svg.rect(bx1, box.y + box.h - 14, bar_w, 14, fill="#fee2e2", stroke=COLOR_V0190, stroke_width=1, rx=2)
            svg.text(bx1 + bar_w / 2, box.y + box.h - 20, "N/A (tripped)", size=9.5, weight="600", fill=COLOR_V0190, anchor="middle")

        # Bar 2: 6bcbf8cf-45conn PG runs + explicit 0 CRDs label
        bx2 = cx + gap / 2
        pg_runs = m_t[c]["pgRunsCreated"]
        bh2 = (pg_runs / y_max) * box.h
        by2 = box.y + box.h - bh2
        svg.rect(bx2, by2, bar_w, bh2, fill=COLOR_TUNED, rx=3)
        svg.text(bx2 + bar_w / 2, by2 - 18, f"{pg_runs:,} PG", size=10.5, weight="700", fill=COLOR_TUNED, anchor="middle")
        svg.text(bx2 + bar_w / 2, by2 - 5, "(0 CRDs)", size=9.5, weight="600", fill=COLOR_PG_ALT, anchor="middle")

    svg.text(box.x + box.w / 2, box.y + box.h + 44, "Ramp Concurrency Step", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")
    return svg.render()


def build_s3a_payload_chart(v0190: dict, hard: dict, tuned: dict) -> str:
    svg = start_card(
        1120,
        460,
        "Suite S3a: Checkpoint Payload Ramp (10 KB -> 2 MB, 20 workers × 5 saves)",
        "Volatile Redis (v0.19.0) vs. PostgreSQL 25 conns (5877ed2b) vs. PostgreSQL 45 conns + 1-CTE no-echo (6bcbf8cf-45conn)",
    )
    draw_legend(
        svg,
        28,
        78,
        [
            ("v0.19.0 (volatile Redis)", COLOR_V0190, "bar"),
            ("5877ed2b (PG 25 conns)", COLOR_HARD, "bar"),
            ("6bcbf8cf-45conn (PG 45 conns + 1-CTE no-echo)", COLOR_TUNED, "bar"),
        ],
    )

    sizes = [10, 100, 500, 2048]
    by_kb = lambda rep: {s["payloadKB"]: s for s in rep["s3Payloads"]}
    m_v0, m_h, m_t = by_kb(v0190), by_kb(hard), by_kb(tuned)

    def draw_panel(box: Box, title: str, y_max: float, y_ticks: list[float], y_fmt: Callable[[float], str], y_label: str, extract: Callable[[dict], float], val_fmt: Callable[[float], str]) -> None:
        svg.text(box.x + box.w / 2, box.y - 12, title, size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
        draw_grid(svg, box, y_max, y_ticks, y_fmt, y_label)
        group_w = box.w / len(sizes)
        bar_w = 24.0
        gap = 5.0
        total_w = 3 * bar_w + 2 * gap
        series = [(m_v0, COLOR_V0190), (m_h, COLOR_HARD), (m_t, COLOR_TUNED)]

        for i, kb in enumerate(sizes):
            gx = box.x + (i + 0.5) * group_w
            lbl = "2 MB" if kb == 2048 else f"{kb} KB"
            svg.text(gx, box.y + box.h + 20, lbl, size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
            start_x = gx - total_w / 2
            for j, (src, color) in enumerate(series):
                val = extract(src[kb])
                bh = max(2.0, (val / y_max) * box.h)
                bx = start_x + j * (bar_w + gap)
                by = box.y + box.h - bh
                svg.rect(bx, by, bar_w, bh, fill=color, rx=2.5)
                svg.text(bx + bar_w / 2, by - 5, val_fmt(val), size=9.5, weight="700", fill=color, anchor="middle")
        svg.text(box.x + box.w / 2, box.y + box.h + 42, "Checkpoint Compressed Payload Size", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    left = Box(84, 118, 456, 280)
    draw_panel(
        left,
        "Sustained Write Bandwidth (MB/s — higher is better)",
        100.0,
        [0, 25, 50, 75, 100],
        lambda v: f"{int(v)}",
        "Bandwidth (MB/s)",
        lambda s: s["throughputMBs"],
        lambda v: f"{v + 1e-6:.1f}",
    )

    right = Box(630, 118, 456, 280)
    draw_panel(
        right,
        "p99 Checkpoint Save Latency (ms — lower is better)",
        2400.0,
        [0, 600, 1200, 1800, 2400],
        lambda v: f"{int(v):,}",
        "p99 Latency (ms)",
        lambda s: s["stats"]["p99Ms"],
        lambda v: f"{round_half_up_int(v):,}",
    )
    return svg.render()


def build_s3b_contention_chart(hard: dict, tuned: dict) -> str:
    svg = start_card(
        1120,
        460,
        "Suite S3b: PostgreSQL RecordSpend Lock Contention (0 Errors, 0 Deadlocks)",
        "5877ed2b (25 PG conns, 5 queries/op) vs. 6bcbf8cf-45conn (45 PG conns, single-CTE); v0.19.0 had no PG spend ledger",
    )
    draw_legend(
        svg,
        28,
        78,
        [
            ("5877ed2b (25 PG conns, 5 queries/op)", COLOR_HARD, "line"),
            ("6bcbf8cf-45conn (45 PG conns + single-CTE)", COLOR_TUNED, "line"),
        ],
    )

    writers = [1, 10, 25, 50, 100]
    by_mw = lambda rep, mode: {s["writers"]: s for s in rep["s3Contention"] if s["mode"] == mode}

    # Left: distinct_runs throughput (rps)
    left = Box(84, 118, 456, 280)
    svg.text(left.x + left.w / 2, left.y - 12, "distinct_runs Throughput (no row lock conflict — higher is better)", size=12.5, weight="700", fill=COLOR_SLATE, anchor="middle")
    draw_grid(svg, left, 900.0, [0, 300, 600, 900], lambda v: f"{int(v)}", "Throughput (ops/s)")
    for i, w in enumerate(writers):
        px = map_x_cat(left, i, len(writers))
        svg.text(px, left.y + left.h + 20, f"w={w}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(left.x + left.w / 2, left.y + left.h + 42, "Concurrent Writers (×5 updates/writer)", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    hd = by_mw(hard, "distinct_runs")
    td = by_mw(tuned, "distinct_runs")
    svg.polyline([(map_x_cat(left, i, len(writers)), map_y(left, hd[w]["stats"]["rps"], 900)) for i, w in enumerate(writers)], stroke=COLOR_HARD, stroke_width=2.6)
    svg.polyline([(map_x_cat(left, i, len(writers)), map_y(left, td[w]["stats"]["rps"], 900)) for i, w in enumerate(writers)], stroke=COLOR_TUNED, stroke_width=3.0)

    off_hd = {1: (-8, 2, "end"), 10: (10, 15, "start"), 25: (0, 17, "middle"), 50: (0, 17, "middle"), 100: (0, 17, "middle")}
    off_td = {1: (0, -11, "middle"), 10: (-8, -11, "end"), 25: (0, -11, "middle"), 50: (0, -11, "middle"), 100: (-4, -11, "middle")}
    for i, w in enumerate(writers):
        px = map_x_cat(left, i, len(writers))
        hv = hd[w]["stats"]["rps"]
        tv = td[w]["stats"]["rps"]
        hy = map_y(left, hv, 900)
        ty = map_y(left, tv, 900)
        svg.circle(px, hy, 4.5, fill=COLOR_HARD)
        svg.circle(px, ty, 5.0, fill=COLOR_TUNED)
        dx, dy, anch = off_hd[w]
        ly_h = min(hy + dy, left.y + left.h - 6)
        svg.text(px + dx, ly_h, f"{hv:.0f}", size=10.5, weight="600", fill=COLOR_HARD, anchor=anch)
        dx, dy, anch = off_td[w]
        ly_t = min(ty + dy, left.y + left.h - 6)
        svg.text(px + dx, ly_t, f"{tv:.0f}", size=10.5, weight="700", fill=COLOR_TUNED, anchor=anch)

    # Right: same_run serialized throughput + w=100 p99 annotation
    right = Box(630, 118, 456, 280)
    svg.text(right.x + right.w / 2, right.y - 12, "same_run Serialized Throughput (hot row lock — higher is better)", size=12.5, weight="700", fill=COLOR_SLATE, anchor="middle")
    draw_grid(svg, right, 110.0, [0, 25, 50, 75, 100], lambda v: f"{int(v)}", "Throughput (ops/s)")
    for i, w in enumerate(writers):
        px = map_x_cat(right, i, len(writers))
        svg.text(px, right.y + right.h + 20, f"w={w}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(right.x + right.w / 2, right.y + right.h + 42, "Concurrent Writers Hitting One run_id", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    hs = by_mw(hard, "same_run")
    ts = by_mw(tuned, "same_run")
    svg.polyline([(map_x_cat(right, i, len(writers)), map_y(right, hs[w]["stats"]["rps"], 110)) for i, w in enumerate(writers)], stroke=COLOR_HARD, stroke_width=2.6)
    svg.polyline([(map_x_cat(right, i, len(writers)), map_y(right, ts[w]["stats"]["rps"], 110)) for i, w in enumerate(writers)], stroke=COLOR_TUNED, stroke_width=3.0)

    for i, w in enumerate(writers):
        px = map_x_cat(right, i, len(writers))
        hv = hs[w]["stats"]["rps"]
        tv = ts[w]["stats"]["rps"]
        hy = map_y(right, hv, 110)
        ty = map_y(right, tv, 110)
        svg.circle(px, hy, 4.5, fill=COLOR_HARD)
        svg.circle(px, ty, 5.0, fill=COLOR_TUNED)
        if w == 100:
            svg.text(px - 10, hy - 11, f"{hv:.1f} rps", size=10.5, weight="700", fill=COLOR_HARD, anchor="end")
            svg.text(px - 10, hy + 16, f"(p99 {hs[w]['stats']['p99Ms']:,.0f}ms)", size=9.5, weight="600", fill=COLOR_HARD, anchor="end")
            svg.text(px - 10, ty - 19, f"{tv:.1f} rps", size=10.5, weight="700", fill=COLOR_TUNED, anchor="end")
            svg.text(px - 10, ty - 7, f"(p99 {ts[w]['stats']['p99Ms']:,.0f}ms)", size=9.5, weight="700", fill=COLOR_TUNED, anchor="end")
        elif w == 1:
            svg.text(px, hy + 17, f"{hv:.1f}", size=10.5, weight="600", fill=COLOR_HARD, anchor="middle")
            svg.text(px - 6, ty - 10, f"{tv:.1f}", size=10.5, weight="700", fill=COLOR_TUNED, anchor="end")
        else:
            svg.text(px, hy + 17, f"{hv:.1f}", size=10.5, weight="600", fill=COLOR_HARD, anchor="middle")
            svg.text(px, ty - 11, f"{tv:.1f}", size=10.5, weight="700", fill=COLOR_TUNED, anchor="middle")

    return svg.render()


def build_s4_mtls_chart(stress: dict) -> str:
    svg = start_card(
        1120,
        470,
        "Suite S4: mTLS /v1/bind & IdleReclaimer Churn Ramp",
        "TLS 1.3 mutual-auth sidecar binding (pooled keep-alive vs. cold handshake per bind) + immediate reclamation",
    )
    draw_legend(
        svg,
        28,
        78,
        [
            ("mTLS pooled keep-alive", COLOR_TUNED, "line"),
            ("mTLS cold handshake per bind", COLOR_HARD, "line"),
            ("5% error circuit breaker", COLOR_SLA, "dash"),
        ],
    )

    concs = [10, 50, 100, 250]
    by_mc = lambda m: {s["concurrency"]: s for s in stress["s4Bind"] if s["mode"] == m}
    mp, mc = by_mc("mtls_pooled"), by_mc("mtls_cold_handshake")

    left = Box(84, 118, 456, 280)
    svg.text(left.x + left.w / 2, left.y - 12, "mTLS Bind Throughput (k ops/sec — higher is better)", size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
    draw_grid(svg, left, 140.0, [0, 35, 70, 105, 140], lambda v: f"{int(v)}k", "Throughput (k binds/s)")
    for i, c in enumerate(concs):
        px = map_x_cat(left, i, len(concs))
        svg.text(px, left.y + left.h + 20, f"c={c}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(left.x + left.w / 2, left.y + left.h + 42, "Concurrent Workers Against Single Pod :9444", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    pts_p = [(map_x_cat(left, i, len(concs)), map_y(left, mp[c]["bindStats"]["rps"] / 1000.0, 140.0)) for i, c in enumerate(concs) if c in mp]
    pts_c = [(map_x_cat(left, i, len(concs)), map_y(left, mc[c]["bindStats"]["rps"] / 1000.0, 140.0)) for i, c in enumerate(concs) if c in mc]
    svg.polyline(pts_p, stroke=COLOR_TUNED, stroke_width=3.0)
    svg.polyline(pts_c, stroke=COLOR_HARD, stroke_width=2.6)

    for i, c in enumerate(concs):
        px = map_x_cat(left, i, len(concs))
        if c in mp:
            v = mp[c]["bindStats"]["rps"] / 1000.0
            py = map_y(left, v, 140.0)
            svg.circle(px, py, 5.0, fill=COLOR_TUNED)
            lbl = f"{v:.1f}k (TRIP)" if mp[c]["tripped"] else f"{v:.1f}k"
            svg.text(px, py - 11, lbl, size=10.5, weight="700", fill=COLOR_TUNED, anchor="middle")
        if c in mc:
            v = mc[c]["bindStats"]["rps"] / 1000.0
            py = map_y(left, v, 140.0)
            svg.circle(px, py, 4.5, fill=COLOR_HARD)
            lbl = f"{v:.1f}k (TRIP)" if mc[c]["tripped"] else f"{v:.1f}k"
            svg.text(px, py + 17, lbl, size=10, weight="600", fill=COLOR_HARD, anchor="middle")

    right = Box(630, 118, 456, 280)
    svg.text(right.x + right.w / 2, right.y - 12, "Bind Tail p99 Latency (ms — lower is better)", size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
    draw_grid(svg, right, 50.0, [0, 10, 20, 30, 40, 50], lambda v: f"{int(v)}", "p99 Latency (ms)")
    for i, c in enumerate(concs):
        px = map_x_cat(right, i, len(concs))
        svg.text(px, right.y + right.h + 20, f"c={c}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(right.x + right.w / 2, right.y + right.h + 42, "Concurrent Workers Against Single Pod :9444", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    pts_pr = [(map_x_cat(right, i, len(concs)), map_y(right, mp[c]["bindStats"]["p99Ms"], 50.0)) for i, c in enumerate(concs) if c in mp]
    pts_cr = [(map_x_cat(right, i, len(concs)), map_y(right, mc[c]["bindStats"]["p99Ms"], 50.0)) for i, c in enumerate(concs) if c in mc]
    svg.polyline(pts_pr, stroke=COLOR_TUNED, stroke_width=3.0)
    svg.polyline(pts_cr, stroke=COLOR_HARD, stroke_width=2.6)

    for i, c in enumerate(concs):
        px = map_x_cat(right, i, len(concs))
        if c in mp:
            v = mp[c]["bindStats"]["p99Ms"]
            py = map_y(right, v, 50.0)
            svg.circle(px, py, 5.0, fill=COLOR_TUNED)
            svg.text(px, min(py + 16, right.y + right.h - 6), f"{v:.1f}ms", size=10.5, weight="700", fill=COLOR_TUNED, anchor="middle")
        if c in mc:
            v = mc[c]["bindStats"]["p99Ms"]
            py = map_y(right, v, 50.0)
            svg.circle(px, py, 4.5, fill=COLOR_HARD)
            svg.text(px, py - 11, f"{v:.1f}ms", size=10, weight="600", fill=COLOR_HARD, anchor="middle")

    return svg.render()


def build_s5_sse_chart(stress: dict) -> str:
    svg = start_card(
        1120,
        470,
        "Suite S5: High-Fanout Live SSE Streaming Ramp (Redis + PostgreSQL)",
        "Simultaneous GET /api/deployments/.../stream subscribers receiving live token bursts + __terminal__ wake-ups (0.00% errors)",
    )
    draw_legend(
        svg,
        28,
        78,
        [
            ("Completion p99 (ms)", COLOR_HARD, "line"),
            ("TTFT p99 (ms)", COLOR_TUNED, "line"),
            ("5,000 ms SSE SLA", COLOR_SLA, "dash"),
        ],
    )

    steps = stress["s5SSE"]
    concs = [s["concurrency"] for s in steps]

    left = Box(84, 118, 456, 280)
    svg.text(left.x + left.w / 2, left.y - 12, "TTFT & End-to-End Completion p99 Latency (ms)", size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
    y_max = 5500.0
    draw_grid(svg, left, y_max, [0, 1000, 2000, 3000, 4000, 5000], lambda v: f"{int(v):,}", "Latency (ms)")
    sla_y = map_y(left, 5000.0, y_max)
    svg.line(left.x, sla_y, left.x + left.w, sla_y, stroke=COLOR_SLA, stroke_width=1.8, dash="6 4")
    svg.text(left.x + 8, sla_y - 6, "5,000 ms SSE SLA", size=10.5, weight="700", fill=COLOR_SLA)
    for i, c in enumerate(concs):
        px = map_x_cat(left, i, len(concs))
        svg.text(px, left.y + left.h + 20, f"c={c}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(left.x + left.w / 2, left.y + left.h + 42, "Simultaneous Open SSE Streams", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    pts_comp = [(map_x_cat(left, i, len(concs)), map_y(left, s["completeStats"]["p99Ms"], y_max)) for i, s in enumerate(steps)]
    pts_ttft = [(map_x_cat(left, i, len(concs)), map_y(left, s["ttftStats"]["p99Ms"], y_max)) for i, s in enumerate(steps)]
    svg.polyline(pts_comp, stroke=COLOR_HARD, stroke_width=2.8)
    svg.polyline(pts_ttft, stroke=COLOR_TUNED, stroke_width=3.0)

    for i, s in enumerate(steps):
        px = map_x_cat(left, i, len(concs))
        cv = s["completeStats"]["p99Ms"]
        tv = s["ttftStats"]["p99Ms"]
        cy, ty = map_y(left, cv, y_max), map_y(left, tv, y_max)
        svg.circle(px, cy, 4.5, fill=COLOR_HARD)
        svg.circle(px, ty, 5.0, fill=COLOR_TUNED)
        svg.text(px, cy - 11, f"{cv:,.0f}", size=10, weight="700", fill=COLOR_HARD, anchor="middle")
        svg.text(px, min(ty + 17, left.y + left.h - 6), f"{tv:,.0f}", size=10, weight="700", fill=COLOR_TUNED, anchor="middle")

    right = Box(630, 118, 456, 280)
    svg.text(right.x + right.w / 2, right.y - 12, "Redis Memory Footprint Under SSE Fanout (MB)", size=13, weight="700", fill=COLOR_SLATE, anchor="middle")
    draw_grid(svg, right, 60.0, [0, 15, 30, 45, 60], lambda v: f"{int(v)} MB", "Redis Used Memory (MB)")
    for i, c in enumerate(concs):
        px = map_x_cat(right, i, len(concs))
        svg.text(px, right.y + right.h + 20, f"c={c}", size=11, weight="600", fill=COLOR_MUTED, anchor="middle")
    svg.text(right.x + right.w / 2, right.y + right.h + 42, "Simultaneous Open SSE Streams (0.00% Errors)", size=11.5, weight="600", fill=COLOR_MUTED, anchor="middle")

    pts_m = [(map_x_cat(right, i, len(concs)), map_y(right, s["redisMemAfter"] / (1024 * 1024), 60.0)) for i, s in enumerate(steps)]
    svg.polyline(pts_m, stroke=COLOR_TUNED, stroke_width=3.0)
    for i, s in enumerate(steps):
        px = map_x_cat(right, i, len(concs))
        mb = s["redisMemAfter"] / (1024 * 1024)
        py = map_y(right, mb, 60.0)
        svg.circle(px, py, 5.0, fill=COLOR_TUNED)
        svg.text(px, py - 11, f"{mb:.1f} MB", size=10.5, weight="700", fill=COLOR_TUNED, anchor="middle")

    return svg.render()


def main() -> None:
    parser = argparse.ArgumentParser(description="Generate SVG benchmark charts.")
    parser.add_argument("--v0190", default="hack/bench/results/ramp-v0190.json")
    parser.add_argument("--hardened", default="hack/bench/results/ramp-5877ed2b.json")
    parser.add_argument("--tuned", default="hack/bench/results/ramp-6bcbf8cf-45conn.json")
    parser.add_argument("--stress", default="hack/bench/results/stress-phase5.json")
    parser.add_argument("--out-dir", default="docs/benchmarks")
    args = parser.parse_args()

    v0190 = json.loads(Path(args.v0190).read_text())
    hard = json.loads(Path(args.hardened).read_text())
    tuned = json.loads(Path(args.tuned).read_text())

    out = Path(args.out_dir)
    out.mkdir(parents=True, exist_ok=True)

    charts = {
        "s1-concurrency-ramp.svg": build_s1_concurrency_chart(v0190, hard, tuned),
        "s1-etcd-crds.svg": build_s1_etcd_crd_chart(v0190, tuned),
        "s3a-checkpoint-payload.svg": build_s3a_payload_chart(v0190, hard, tuned),
        "s3b-spend-contention.svg": build_s3b_contention_chart(hard, tuned),
    }
    stress_path = Path(args.stress)
    if stress_path.exists():
        stress = json.loads(stress_path.read_text())
        charts["s4-mtls-bind.svg"] = build_s4_mtls_chart(stress)
        charts["s5-sse-fanout.svg"] = build_s5_sse_chart(stress)

    for name, content in charts.items():
        path = out / name
        path.write_text(content, encoding="utf-8")
        print(f"wrote {path}")


if __name__ == "__main__":
    main()
