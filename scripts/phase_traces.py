#!/usr/bin/env python3
"""Memory and CPU inside one replicate, per tool, with the typical stage boundaries: denet samples of every
timed replicate, aligned on the obkit stage events (each stage stretched to its median length) and pooled.

    scripts/phase_traces.py [--own-x] OUT.{svg,pdf,png} SIZE RESULT_DIR[=LABEL] ...
RESULT_DIR: <results repo>/<account>/<name>/<version>; --own-x: a time axis per tool instead of a shared one. Needs matplotlib.

denet samples about once a second, so a fast tool has a few samples per replicate: pooling is what fills its curve.
"""
import glob
import json
import math
import statistics as st
import sys
from datetime import datetime

import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt

STAGES = [("stage:pca", "PCA", "#257de0"), ("stage:knn", "kNN + graph", "#f47230"), ("stage:cluster", "clustering", "#00b894")]
INK, INK2, GRID = "#191919", "#666666", "#e6e6e6"
SKIP = {"write"}   # deferred in a fused run: microseconds inside a stage


def ts(e):
    return datetime.fromisoformat(e["ts"].replace("Z", "+00:00")).timestamp()


def replicates(events):
    """Per replicate: {stage: (start, end)} and [(stage, step, start, end)] for the module's own phases."""
    out, cur, stage, open_ = [], None, None, {}
    for e in events:
        n, t = e["event"], ts(e)
        if n == "replicate":
            if e["phase"] == "start":
                cur = ({}, [])
            else:
                out.append(cur)
                cur = stage = None
        elif cur is None:
            continue
        elif n.startswith("stage:"):
            stage = n if e["phase"] == "start" else None
            if e["phase"] == "start":
                open_[n] = t
            else:
                cur[0][n] = (open_[n], t)
        elif stage and n not in SKIP:
            if e["phase"] == "start":
                open_[n] = t
            else:
                cur[1].append((stage, n, open_[n], t))
    return out


def tool(path, size):
    reps, samples = [], []
    for ev in glob.glob(f"{path}/*/*/{size}/data/*/.*/pipeline/*/.*/obkit-events.jsonl"):
        if "/pipeline/reference/" in ev:
            continue
        r = replicates([json.loads(l) for l in open(ev)])
        tree = [json.loads(l) for l in open(ev.replace("obkit-events", "denet"))]
        tree = [x["aggregated"] for x in tree if x["kind"] == "tree"]
        reps += r
        samples += [(x["ts_ms"] / 1000, x["mem_rss_kb"] / 1048576, x["cpu_usage"] / 100, rep) for rep in r for x in tree
                    if rep[0]["stage:pca"][0] <= x["ts_ms"] / 1000 <= rep[0]["stage:cluster"][1]]
    assert reps, f"no replicates under {path} at {size}"
    lengths = {s: [r[0][s][1] - r[0][s][0] for r in reps] for s, *_ in STAGES}
    med = {s: st.median(v) for s, v in lengths.items()}
    start, t = {}, 0
    for s, *_ in STAGES:
        start[s], t = t, t + med[s]
    pts = []
    for x, rss, cpu, (stages, _) in samples:
        for s, (a, b) in stages.items():
            if a <= x <= b:
                pts.append((start[s] + (x - a) / (b - a) * med[s], rss, cpu))
    steps = {}   # the module's phases, as median fractions of their stage
    for stages, inner in reps:
        for s, n, a, b in inner:
            lo, hi = stages[s]
            steps.setdefault((s, n), []).append(((a - lo) / (hi - lo), (b - lo) / (hi - lo)))
    steps = [(n, start[s] + st.median(a for a, _ in v) * med[s], start[s] + st.median(b for _, b in v) * med[s])
             for (s, n), v in steps.items()]
    ends = [[r[0][s][1] - r[0]["stage:pca"][0] for r in reps] for s, *_ in STAGES]
    return dict(n=len(reps), med=med, start=start, total=t, wall=st.median(ends[-1]), pts=sorted(pts), steps=sorted(steps, key=lambda x: x[1]), ends=ends)


def smooth(p, bw):
    """Gaussian-kernel mean of [(x, y)] over the span of its points. Per stage, so a step at a boundary stays a step."""
    lo, hi = p[0][0], p[-1][0]
    xs = [lo + (hi - lo) * i / 99 for i in range(100)]
    w = [[math.exp(-.5 * ((x - a) / bw) ** 2) for a, _ in p] for x in xs]
    return xs, [sum(k * y for k, (_, y) in zip(row, p)) / sum(row) for row in w]


def main():
    own = "--own-x" in sys.argv   # each tool on its own time axis, to see inside the fast ones
    out, size, *dirs = [a for a in sys.argv[1:] if a != "--own-x"]
    T = [(d.partition("=")[2] or d, tool(d.partition("=")[0], size)) for d in dirs]
    longest = max(d["total"] for _, d in T)
    plt.rcParams.update({"font.family": "sans-serif", "font.size": 9, "svg.fonttype": "none", "text.color": INK,
                         "axes.labelcolor": INK2, "xtick.color": INK2, "ytick.color": INK2})
    fig, ax = plt.subplots(len(T), 2, figsize=(9.6, 1.75 * len(T) + 1.5), sharey="col", squeeze=False)
    for i, (label, d) in enumerate(T):
        xmax = d["total"] if own else longest
        for j, (k, name) in enumerate([(1, "Process memory, GB"), (2, "CPU cores in use")]):
            a = ax[i][j]
            bw = d["total"] * max(0.006, 1.5 / len(d["pts"]))   # as narrow as the samples allow: wider flattens short peaks
            for s, sname, c in STAGES:
                a.axvspan(d["start"][s], d["start"][s] + d["med"][s], color=c, alpha=0.13, lw=0)
                a.axvline(d["start"][s] + d["med"][s], color=c, lw=1.2)
                p = [(x[0], x[k]) for x in d["pts"] if d["start"][s] <= x[0] <= d["start"][s] + d["med"][s]]
                if p:
                    a.scatter(*zip(*p), s=8, color=c, lw=0, alpha=0.35, zorder=3)
                if len(p) > 2:
                    a.plot(*smooth(p, bw), color="white", lw=3, zorder=4, solid_capstyle="round")
                    a.plot(*smooth(p, bw), color=c, lw=2, zorder=5, solid_capstyle="round")
            a.set_xlim(0, xmax * 1.005)
            a.grid(axis="y", color=GRID, lw=0.6)
            a.set_axisbelow(True)
            for sp in ("top", "right", "left"):
                a.spines[sp].set_visible(False)
            a.spines["bottom"].set_color("#bbbbbb")
            a.tick_params(length=0)
            if i == 0:
                a.set_title(name, loc="left", fontsize=9, color=INK2, pad=18)
            top = a.get_xaxis_transform()
            for n, lo, hi in d["steps"]:   # the module's own steps, when long enough to label
                if hi - lo > 0.04 * xmax:
                    a.text((lo + hi) / 2, 1.02, n, transform=top, ha="center", va="bottom", fontsize=7, color=INK2)
                    a.plot([lo + .003 * xmax, hi - .003 * xmax], [1.0, 1.0], transform=top, color="#999999", lw=1, clip_on=False)
        ax[i][0].set_ylabel(f"{label}\n{d['wall']:.1f} s", rotation=0, ha="right", va="center", color=INK, labelpad=12)
        print(f"{label}: {d['n']} replicates, {len(d['pts'])} samples; ends (median, min-max s):",
              ", ".join(f"{s[1]} {st.median(e):.2f} ({min(e):.2f}-{max(e):.2f})" for s, e in zip(STAGES, d["ends"])),
              "| peak RSS by stage GB:", {s[1]: round(max([x[1] for x in d["pts"] if d["start"][s[0]] <= x[0] <= d["start"][s[0]] + d["med"][s[0]]] or [0]), 2) for s in STAGES})
        print("   steps:", [(n, round(lo, 1), round(hi, 1), round(max([x[1] for x in d["pts"] if lo <= x[0] <= hi] or [0]), 1)) for n, lo, hi in d["steps"]])
    for a in ax:
        a[0].set_ylim(bottom=0)
        a[1].set_ylim(0, 8.4)
    for a in ax[-1]:
        a.set_xlabel("seconds within a replicate" + (" (scale differs per tool)" if own else ""))
    fig.legend(handles=[plt.Rectangle((0, 0), 1, 1, color=c, alpha=0.8) for *_, c in STAGES], labels=[s[1] for s in STAGES],
               loc="upper right", bbox_to_anchor=(0.995, 0.935), ncol=3, frameon=False, fontsize=9)
    cells = f"{int(size.split('_')[0].removesuffix('k')) * 1000:,}"
    n = sorted({d["n"] for _, d in T})
    fig.text(0.012, 0.985, f"Memory and CPU use from PCA to clusters, {cells} cells", fontsize=13, weight="bold", va="top")
    fig.text(0.012, 0.957, f"One replicate per tool: denet samples pooled over {'-'.join(map(str, n))} timed replicates (dots), smoothed within each stage (lines);\n"
             "vertical lines are median stage ends. Time below each name: median per replicate. Host memory only (rapids also uses the GPU).",
             fontsize=8, color=INK2, va="top", linespacing=1.4)
    fig.tight_layout(rect=(0, 0, 1, 0.925))
    fig.savefig(out, dpi=170)


if __name__ == "__main__":
    main()
