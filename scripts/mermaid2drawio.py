#!/usr/bin/env python3
"""Convert Mermaid sequence diagrams in Markdown files into native draw.io diagrams.

Every ```mermaid fenced block in the given Markdown (or .mmd) files becomes a
.drawio file made of real draw.io shapes (UML lifelines, message edges, notes,
combined fragments), so it can be restyled and edited in draw.io afterwards.

Standard library only. Usage:

    scripts/mermaid2drawio.py docs/design.md            # writes docs/diagrams/<name>.drawio
    scripts/mermaid2drawio.py -o out/ docs/*.md

Directives (Mermaid comments, ignored by Mermaid itself):

    %% drawio: write-path        output file name (default: <md-stem>-<n>)
    %% icon <participant> <icon> icon shown in the participant header (see ICONS)

Supported: sequenceDiagram with participant/actor (+ "as" aliases), autonumber,
messages (->> -->> -> --> -x --x -) --)), activation markers (+/-, ignored),
Note left of/right of/over, and par/and, alt/else, opt, loop, critical/option,
break fragments (nestable). Anything else is a hard error rather than a silent
mis-render. Other diagram types are reported and skipped.
"""

from __future__ import annotations

import argparse
import base64
import html
import pathlib
import re
import sys
from dataclasses import dataclass, field

ROOT = pathlib.Path(__file__).resolve().parent.parent
ICON_DIR = ROOT / "docs" / "icons"

# Icon name -> image source. Local files are inlined as data URIs so renders are
# reproducible; remote URLs are draw.io's own icon/stencil library.
ICONS = {
    "go": ICON_DIR / "go.svg",
    "laptop": ICON_DIR / "laptop.svg",
    "postgresql": "https://icons.diagrams.net/assets/apps-and-system-logos/1/PostgreSQL.svg",
    "git": "https://icons.diagrams.net/icon-cache1/Brands_Pack-2317/git-1353.svg",
    "ssd": "https://app.diagrams.net/img/lib/azure2/general/SSD.svg",
}

# ---- layout constants (px) -------------------------------------------------
MARGIN_X = 30
TOP = 20
HEADER_W, HEADER_H = 150, 50
MIN_GAP = 175           # min distance between lifeline centres
ROW = 34                # vertical space per single-line message
LINE_H = 14             # extra height per additional label line
CHAR_W = 6.3            # rough width of one 11px character
FRAG_HEAD = 34          # space taken by a fragment's top tab
FRAG_SEP = 26           # space taken by an and/else separator
FRAG_TAIL = 14
FRAG_PAD = 90           # horizontal padding of a fragment around lifelines
NOTE_PAD = 12

FONT = "fontSize=11;fontFamily=Helvetica;"
C_LINE = "#333333"
C_FRAME = "#7A7A7A"
C_NOTE_FILL, C_NOTE_STROKE = "#FFF5AD", "#C9B740"
C_BADGE = "#333333"
C_HEAD_FILL, C_HEAD_STROKE = "#E8F1FB", "#4A7EBB"

ARROWS = {
    # mermaid arrow: (dashed, endArrow, endFill)
    "->>": (False, "block", 1),
    "-->>": (True, "block", 1),
    "->": (False, "none", 0),
    "-->": (True, "none", 0),
    "-x": (False, "cross", 0),
    "--x": (True, "cross", 0),
    "-)": (False, "open", 0),
    "--)": (True, "open", 0),
}
ARROW_RE = "|".join(re.escape(a) for a in sorted(ARROWS, key=len, reverse=True))
MSG_RE = re.compile(rf"^([\w.]+)\s*({ARROW_RE})\s*[+-]?\s*([\w.]+)\s*:\s*(.*)$")
PART_RE = re.compile(r"^(participant|actor)\s+([\w.]+)(?:\s+as\s+(.+))?$")
NOTE_RE = re.compile(r"^note\s+(left of|right of|over)\s+([\w.]+(?:\s*,\s*[\w.]+)?)\s*:\s*(.*)$", re.I)
FRAG_START = {"par", "alt", "opt", "loop", "critical", "break", "rect"}
FRAG_SEPS = {"and": "par", "else": "alt", "option": "critical"}


class ConvertError(Exception):
    pass


# ---- model -----------------------------------------------------------------
@dataclass
class Msg:
    src: str
    dst: str
    arrow: str
    text: str
    num: int | None


@dataclass
class Note:
    pos: str
    who: list[str]
    text: str


@dataclass
class FragStart:
    kind: str
    label: str


@dataclass
class FragSep:
    label: str


class FragEnd:
    pass


@dataclass
class Diagram:
    name: str
    participants: dict[str, str] = field(default_factory=dict)  # id -> label
    icons: dict[str, str] = field(default_factory=dict)
    events: list = field(default_factory=list)


# ---- parsing ---------------------------------------------------------------
def parse(block: str, default_name: str) -> Diagram:
    d = Diagram(default_name)
    lines = [ln.strip() for ln in block.splitlines()]
    body = [ln for ln in lines if ln and not ln.startswith("%%")]
    if not body or body[0] != "sequenceDiagram":
        raise ConvertError(f"unsupported diagram type: {body[0] if body else '(empty)'}")

    autonumber = False
    n = 0
    depth = 0

    def touch(pid: str) -> None:
        d.participants.setdefault(pid, pid)

    for i, ln in enumerate(lines, 1):
        if not ln or ln == "sequenceDiagram":
            continue
        if ln.startswith("%%"):
            m = re.match(r"%%\s*drawio:\s*([\w.-]+)", ln)
            if m:
                d.name = m.group(1)
            m = re.match(r"%%\s*icon\s+([\w.]+)\s+([\w-]+)", ln)
            if m:
                if m.group(2) not in ICONS:
                    raise ConvertError(f"line {i}: unknown icon {m.group(2)!r} (known: {', '.join(ICONS)})")
                d.icons[m.group(1)] = m.group(2)
            continue
        if ln == "autonumber":
            autonumber = True
            continue
        if re.match(r"^(activate|deactivate)\s", ln):
            continue
        if m := PART_RE.match(ln):
            d.participants[m.group(2)] = (m.group(3) or m.group(2)).strip()
            continue
        if m := MSG_RE.match(ln):
            src, arrow, dst, text = m.groups()
            touch(src), touch(dst)
            num = None
            if autonumber:
                n += 1
                num = n
            d.events.append(Msg(src, dst, arrow, text.strip(), num))
            continue
        if m := NOTE_RE.match(ln):
            who = [w.strip() for w in m.group(2).split(",")]
            for w in who:
                touch(w)
            d.events.append(Note(m.group(1).lower(), who, m.group(3).strip()))
            continue
        word, _, rest = ln.partition(" ")
        if word in FRAG_START:
            depth += 1
            d.events.append(FragStart(word, rest.strip()))
            continue
        if word in FRAG_SEPS:
            if depth == 0:
                raise ConvertError(f"line {i}: {word!r} outside a fragment")
            d.events.append(FragSep(rest.strip()))
            continue
        if ln == "end":
            if depth == 0:
                raise ConvertError(f"line {i}: unmatched 'end'")
            depth -= 1
            d.events.append(FragEnd())
            continue
        raise ConvertError(f"line {i}: unsupported syntax: {ln}")

    if depth:
        raise ConvertError("unclosed fragment (missing 'end')")
    return d


# ---- layout + emit ---------------------------------------------------------
def esc(s: str) -> str:
    return html.escape(s, quote=True)


def text_lines(s: str) -> list[str]:
    return re.split(r"<br\s*/?>", s)


def text_width(s: str) -> float:
    plain = [re.sub(r"<[^>]+>", "", t) for t in text_lines(s)]
    return max(len(t) for t in plain) * CHAR_W


def icon_src(name: str) -> str:
    src = ICONS[name]
    if isinstance(src, pathlib.Path):
        return "data:image/svg+xml," + base64.b64encode(src.read_bytes()).decode()
    return src


class Emitter:
    def __init__(self) -> None:
        self.cells: list[str] = []
        self.next_id = 2

    def nid(self) -> str:
        self.next_id += 1
        return f"c{self.next_id}"

    def vertex(self, value, style, x, y, w, h, parent="1", cid=None) -> str:
        cid = cid or self.nid()
        self.cells.append(
            f'<mxCell id="{cid}" value="{esc(value)}" style="{style}" vertex="1" parent="{parent}">'
            f'<mxGeometry x="{x:.0f}" y="{y:.0f}" width="{w:.0f}" height="{h:.0f}" as="geometry"/></mxCell>'
        )
        return cid

    def edge(self, value, style, p0, p1, waypoints=()) -> str:
        cid = self.nid()
        pts = "".join(f'<mxPoint x="{x:.0f}" y="{y:.0f}"/>' for x, y in waypoints)
        pts = f'<Array as="points">{pts}</Array>' if pts else ""
        self.cells.append(
            f'<mxCell id="{cid}" value="{esc(value)}" style="{style}" edge="1" parent="1">'
            f'<mxGeometry relative="1" as="geometry">'
            f'<mxPoint x="{p0[0]:.0f}" y="{p0[1]:.0f}" as="sourcePoint"/>'
            f'<mxPoint x="{p1[0]:.0f}" y="{p1[1]:.0f}" as="targetPoint"/>{pts}'
            f"</mxGeometry></mxCell>"
        )
        return cid


def layout(d: Diagram) -> str:
    ids = list(d.participants)
    col = {p: i for i, p in enumerate(ids)}

    # Horizontal: widen the gap between neighbouring lifelines until every
    # message label fits over the span it crosses.
    gaps = [MIN_GAP] * max(len(ids) - 1, 0)
    for ev in d.events:
        if isinstance(ev, Msg) and ev.src != ev.dst:
            a, b = sorted((col[ev.src], col[ev.dst]))
            need = (text_width(ev.text) + 40) / (b - a)
            for g in range(a, b):
                gaps[g] = max(gaps[g], need)
    cx = {}
    x = MARGIN_X + FRAG_PAD + HEADER_W / 2
    for i, p in enumerate(ids):
        cx[p] = x
        if i < len(gaps):
            x += gaps[i]

    # Vertical pass: assign y to every event; fragments collect the lifelines
    # they touch so their frames can be sized afterwards.
    y = TOP + HEADER_H + 24
    placed = []           # (event, y, extra)
    stack = []            # open fragments
    frames = []
    for ev in d.events:
        if isinstance(ev, Msg):
            extra = (len(text_lines(ev.text)) - 1) * LINE_H
            line_y = y + 18 + extra
            if ev.src == ev.dst:
                placed.append((ev, line_y, None))
                y = line_y + 30
            else:
                placed.append((ev, line_y, None))
                y = line_y + ROW - 18
            for f in stack:
                f["cols"] |= {ev.src, ev.dst}
        elif isinstance(ev, Note):
            h = len(text_lines(ev.text)) * LINE_H + NOTE_PAD
            placed.append((ev, y + 6, h))
            y += h + 18
            for f in stack:
                f["cols"] |= set(ev.who)
        elif isinstance(ev, FragStart):
            f = {"kind": ev.kind, "label": ev.label, "y0": y, "cols": set(), "seps": [], "depth": len(stack)}
            stack.append(f)
            y += FRAG_HEAD
        elif isinstance(ev, FragSep):
            stack[-1]["seps"].append((y + 4, ev.label))
            y += FRAG_SEP
        else:  # FragEnd
            f = stack.pop()
            f["y1"] = y + 4
            if stack:
                stack[-1]["cols"] |= f["cols"]
            frames.append(f)
            y += FRAG_TAIL
    total_h = y + 30
    width = cx[ids[-1]] + HEADER_W / 2 + FRAG_PAD + MARGIN_X if ids else 400

    e = Emitter()

    # Lifelines (with optional icon inside the header).
    for p in ids:
        lid = f"lifeline_{re.sub(r'[^A-Za-z0-9_]', '_', p)}"
        label = d.participants[p]
        icon = d.icons.get(p)
        style = (
            "shape=umlLifeline;perimeter=lifelinePerimeter;whiteSpace=wrap;html=1;container=1;"
            "dropTarget=0;collapsible=0;recursiveResize=0;outlineConnect=0;portConstraint=eastwest;"
            f"size={HEADER_H};fillColor={C_HEAD_FILL};strokeColor={C_HEAD_STROKE};{FONT}fontStyle=1;"
            "dashed=1;dashPattern=4 4;"
        )
        if icon:
            style += "spacingLeft=34;"
        e.vertex(label, style, cx[p] - HEADER_W / 2, TOP, HEADER_W, total_h - TOP, cid=lid)
        if icon:
            e.vertex(
                "",
                f"shape=image;html=1;imageAspect=0;aspect=fixed;image={icon_src(icon)};",
                8, (HEADER_H - 30) / 2, 30, 30, parent=lid,
            )

    # Fragments, outermost first so inner ones sit on top.
    for f in sorted(frames, key=lambda f: f["depth"]):
        cols = f["cols"] or set(ids)
        pad = FRAG_PAD - 12 * f["depth"]
        x0 = min(cx[c] for c in cols) - pad
        x1 = max(cx[c] for c in cols) + pad
        tab_w = max(44, len(f["kind"]) * 8 + 16)
        e.vertex(
            f["kind"],
            "shape=umlFrame;whiteSpace=wrap;html=1;pointerEvents=0;recursiveResize=0;container=0;"
            f"width={tab_w};height=20;fillColor=none;strokeColor={C_FRAME};fontStyle=1;{FONT}",
            x0, f["y0"], x1 - x0, f["y1"] - f["y0"],
        )
        if f["label"]:
            e.vertex(f"[{f['label']}]", f"text;html=1;align=left;verticalAlign=middle;{FONT}fontColor=#555555;labelBackgroundColor=#FFFFFF;",
                     x0 + tab_w + 8, f["y0"], text_width(f['label']) + 16, 20)
        for sy, label in f["seps"]:
            e.edge("", f"endArrow=none;dashed=1;html=1;strokeColor={C_FRAME};", (x0, sy), (x1, sy))
            if label:
                e.vertex(f"[{label}]", f"text;html=1;align=left;verticalAlign=middle;{FONT}fontColor=#555555;labelBackgroundColor=#FFFFFF;",
                         x0 + 8, sy + 2, text_width(label) + 16, 20)

    # Notes and messages.
    badges = []
    for ev, ey, h in placed:
        if isinstance(ev, Note):
            tw = text_width(ev.text) + 24
            xs = [cx[w] for w in ev.who]
            if ev.pos == "over":
                lo, hi = min(xs) - 60, max(xs) + 60
                w = max(hi - lo, tw, 120)
                x0 = (lo + hi) / 2 - w / 2
            elif ev.pos == "left of":
                w = max(tw, 100)
                x0 = xs[0] - w - 12
            else:
                w = max(tw, 100)
                x0 = xs[0] + 12
            e.vertex(ev.text,
                     f"rounded=0;whiteSpace=wrap;html=1;fillColor={C_NOTE_FILL};strokeColor={C_NOTE_STROKE};{FONT}fontSize=10;",
                     x0, ey, w, h)
            continue

        dashed, end, fill = ARROWS[ev.arrow]
        style = (
            f"html=1;rounded=0;endArrow={end};endFill={fill};endSize=8;strokeColor={C_LINE};"
            f"{FONT}labelBackgroundColor=#FFFFFF;verticalAlign=bottom;spacingBottom=2;"
            + ("dashed=1;" if dashed else "")
        )
        x0, x1 = cx[ev.src], cx[ev.dst]
        if ev.src == ev.dst:
            e.edge(ev.text, style + "align=left;spacingLeft=6;",
                   (x0, ey - 8), (x0, ey + 12), [(x0 + 40, ey - 8), (x0 + 40, ey + 12)])
        else:
            e.edge(ev.text, style, (x0, ey), (x1, ey))
        if ev.num is not None:
            badges.append((ev.num, x0, ey))

    # Autonumber badges last so they sit on top of lifelines and arrows.
    for num, bx, by in badges:
        e.vertex(str(num),
                 f"ellipse;html=1;fillColor={C_BADGE};strokeColor=none;fontColor=#FFFFFF;fontSize=9;fontStyle=1;",
                 bx - 9, by - 9, 18, 18)

    cells = "\n    ".join(e.cells)
    return (
        f'<mxfile host="mermaid2drawio">\n'
        f'  <diagram id="{esc(d.name)}" name="{esc(d.name)}">\n'
        f'  <mxGraphModel grid="1" gridSize="10" page="1" pageWidth="{width:.0f}" pageHeight="{total_h:.0f}" background="#FFFFFF">\n'
        f'  <root>\n    <mxCell id="0"/>\n    <mxCell id="1" parent="0"/>\n    {cells}\n  </root>\n'
        f"  </mxGraphModel>\n  </diagram>\n</mxfile>\n"
    )


# ---- driver ----------------------------------------------------------------
FENCE_RE = re.compile(r"^```mermaid[ \t]*\n(.*?)^```", re.S | re.M)


def blocks(path: pathlib.Path) -> list[str]:
    text = path.read_text()
    if path.suffix in (".mmd", ".mermaid"):
        return [text]
    return [m.group(1) for m in FENCE_RE.finditer(text)]


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("inputs", nargs="+", type=pathlib.Path, help="Markdown or .mmd files")
    ap.add_argument("-o", "--out-dir", type=pathlib.Path, default=ROOT / "docs" / "diagrams")
    args = ap.parse_args()

    args.out_dir.mkdir(parents=True, exist_ok=True)
    failed = False
    for path in args.inputs:
        for n, block in enumerate(blocks(path), 1):
            default = f"{path.stem}-{n}"
            try:
                d = parse(block, default)
                out = args.out_dir / f"{d.name}.drawio"
                out.write_text(layout(d))
                print(f"{path}#{n} -> {out.relative_to(ROOT) if out.is_relative_to(ROOT) else out}")
            except ConvertError as err:
                kind = "skip" if "unsupported diagram type" in str(err) else "error"
                print(f"{path}#{n}: {kind}: {err}", file=sys.stderr)
                failed |= kind == "error"
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
