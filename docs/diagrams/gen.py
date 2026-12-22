"""Generate the dce diagrams as standalone SVG (diagram-design skill, mauve profile).

    python3 docs/diagrams/gen.py docs/diagrams

how-to-use.svg belongs to the actuarial walkthrough, so it is written to apps/actuarial/e2e/.
"""
import math
import re
import sys
from pathlib import Path

OUT = Path(sys.argv[1] if len(sys.argv) > 1 else Path(__file__).parent)
E2E = Path(__file__).resolve().parents[2] / "apps" / "actuarial" / "e2e"

PAPER, SURF, INK, MUTED, SOFT = "#1e1e2e", "#313244", "#cdd6f4", "#bac2de", "#a6adc8"
ACC, ACC_T, LINK = "#cba6f7", "rgba(203,166,247,0.12)", "#89b4fa"


def ink(a): return f"rgba(205,214,244,{a})"


KIND = {  # fill, stroke, dash
    "focal": (ACC_T, ACC, None),
    "backend": (SURF, INK, None),
    "store": (ink(0.05), MUTED, None),
    "external": (ink(0.03), ink(0.30), None),
    "input": ("rgba(186,194,222,0.10)", SOFT, None),
    "optional": (ink(0.02), ink(0.30), "4,3"),
}
SANS, MONO, SERIF = "'Geist', sans-serif", "'Geist Mono', monospace", "'Instrument Serif', serif"
FONTS = ("https://fonts.googleapis.com/css2?family=Instrument+Serif:ital@0;1&amp;family=Geist:wght@400;500;600"
         "&amp;family=Geist+Mono:wght@400;500;600&amp;display=swap")


def r4(v): return int(math.ceil(v / 4.0) * 4)
def esc(s): return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


class D:
    def __init__(self, slug, w, h, title, desc, eyebrow, heading, out=None):
        self.slug, self.w, self.h, self.out = slug, w, h, out
        self.title, self.desc = title, desc
        self.zones, self.arrows, self.labels, self.nodes, self.extra = [], [], [], [], []
        self.head = [
            f'<text x="32" y="44" fill="{SOFT}" font-size="8" font-family="{MONO}" letter-spacing="0.18em">{esc(eyebrow)}</text>',
            f'<text x="32" y="80" fill="{INK}" font-size="28" font-family="{SERIF}">{esc(heading)}</text>',
        ]

    def zone(self, x, y, w, h, label):
        lw = r4(len(label) * 5.6 + 16)
        self.zones.append(
            f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="8" fill="{ink(0.02)}" stroke="{ink(0.14)}" stroke-width="0.8"/>'
            f'<rect x="{x + 12}" y="{y - 8}" width="{lw}" height="16" rx="2" fill="{PAPER}"/>'
            f'<text x="{x + 12 + lw // 2}" y="{y + 4}" fill="{SOFT}" font-size="8" font-family="{MONO}" '
            f'text-anchor="middle" letter-spacing="0.14em">{esc(label)}</text>')

    def node(self, x, y, w, h, kind, name, subs=(), tag=None, stacked=False):
        fill, stroke, dash = KIND[kind]
        d = f' stroke-dasharray="{dash}"' if dash else ""
        s = []
        if stacked:
            for off in (8, 4):
                s.append(f'<rect x="{x + off}" y="{y - off}" width="{w}" height="{h}" rx="6" fill="{PAPER}" stroke="{ink(0.22)}" stroke-width="0.8"/>')
        s.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="6" fill="{PAPER}"/>')
        s.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="6" fill="{fill}" stroke="{stroke}" stroke-width="1"{d}/>')
        cx = x + w // 2
        if tag:
            tw = r4(len(tag) * 5.2 + 10)
            s.append(f'<rect x="{x + 8}" y="{y + 8}" width="{tw}" height="12" rx="2" fill="none" stroke="{stroke}" opacity="0.6" stroke-width="0.8"/>')
            s.append(f'<text x="{x + 8 + tw // 2}" y="{y + 17}" fill="{stroke}" font-size="7" font-family="{MONO}" text-anchor="middle" letter-spacing="0.08em">{esc(tag)}</text>')
        n = len(subs)
        ny = y + h // 2 + 4 - 8 * n + (4 if tag else 0)
        s.append(f'<text x="{cx}" y="{ny}" fill="{INK}" font-size="12" font-weight="600" font-family="{SANS}" text-anchor="middle">{esc(name)}</text>')
        for i, sub in enumerate(subs):
            s.append(f'<text x="{cx}" y="{ny + 16 + 12 * i}" fill="{SOFT}" font-size="9" font-family="{MONO}" text-anchor="middle">{esc(sub)}</text>')
        self.nodes.append("".join(s))

    def arrow(self, d, color=MUTED, dashed=False, marker=None, start=False, width=1.2):
        m = marker or {MUTED: "arrow", ACC: "arrow-accent", LINK: "arrow-link"}.get(color, "arrow")
        da = ' stroke-dasharray="5,4"' if dashed else ""
        ms = f' marker-start="url(#{m}-start)"' if start else ""
        self.arrows.append(f'<path d="{d}" fill="none" stroke="{color}" stroke-width="{width}"{da}{ms} marker-end="url(#{m})"/>')

    def label(self, x, y, text, side="above", color=SOFT):
        """above/below: horizontal line at y centred on x; left/right: vertical line at x centred on y."""
        w = r4(len(text) * 5.44 + 12)
        if side == "above":
            mx, my = x - w // 2, y - 20
        elif side == "below":
            mx, my = x - w // 2, y + 8
        elif side == "right":
            mx, my = x + 8, y - 6
        else:
            mx, my = x - 8 - w, y - 6
        self.labels.append(
            f'<rect x="{mx}" y="{my}" width="{w}" height="12" rx="2" fill="{PAPER}"/>'
            f'<text x="{mx + w // 2}" y="{my + 9}" fill="{color}" font-size="8" font-family="{MONO}" '
            f'text-anchor="middle" letter-spacing="0.06em">{esc(text)}</text>')

    def legend(self, y, items):
        s = [f'<line x1="32" y1="{y - 8}" x2="{self.w - 32}" y2="{y - 8}" stroke="{ink(0.10)}" stroke-width="0.8"/>',
             f'<text x="32" y="{y + 16}" fill="{SOFT}" font-size="8" font-family="{MONO}" letter-spacing="0.14em">LEGEND</text>']
        x = 108
        for kind, text in items:
            if kind in KIND:
                fill, stroke, dash = KIND[kind]
                d = f' stroke-dasharray="{dash}"' if dash else ""
                s.append(f'<rect x="{x}" y="{y + 8}" width="16" height="12" rx="2" fill="{fill}" stroke="{stroke}" stroke-width="1"{d}/>')
            else:
                color, dashed = {"call": (MUTED, False), "api": (LINK, False), "back": (MUTED, True),
                                 "acc": (ACC, False), "accd": (ACC, True)}[kind]
                da = ' stroke-dasharray="5,4"' if dashed else ""
                s.append(f'<line x1="{x}" y1="{y + 14}" x2="{x + 20}" y2="{y + 14}" stroke="{color}" stroke-width="1.2"{da}/>')
            s.append(f'<text x="{x + 28}" y="{y + 17}" fill="{MUTED}" font-size="9" font-family="{SANS}">{esc(text)}</text>')
            x += 28 + r4(len(text) * 5.2) + 24
        self.extra.append("".join(s))

    def render(self):
        markers = []
        for mid, col in (("arrow", MUTED), ("arrow-accent", ACC), ("arrow-link", LINK), ("arrow-soft", ink(0.45))):
            markers.append(f'<marker id="{mid}" markerWidth="8" markerHeight="6" refX="7" refY="3" orient="auto"><polygon points="0 0, 8 3, 0 6" fill="{col}"/></marker>')
            markers.append(f'<marker id="{mid}-start" markerWidth="8" markerHeight="6" refX="1" refY="3" orient="auto"><polygon points="8 0, 0 3, 8 6" fill="{col}"/></marker>')
        svg = (
            f'<?xml version="1.0" encoding="UTF-8"?>\n'
            f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {self.w} {self.h}" width="{self.w}" height="{self.h}" '
            f'role="img" aria-labelledby="{self.slug}-title {self.slug}-desc">\n'
            f'<title id="{self.slug}-title">{esc(self.title)}</title>\n'
            f'<desc id="{self.slug}-desc">{esc(self.desc)}</desc>\n'
            f'<defs><style>@import url(\'{FONTS}\');</style>{"".join(markers)}</defs>\n'
            f'<rect width="100%" height="100%" fill="{PAPER}"/>\n'
            + "\n".join(self.head + self.zones + self.arrows + self.labels + self.nodes + self.extra)
            + "\n</svg>\n")
        svg = re.sub(r'(fill|stroke)="rgba\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d*\.?\d+)\s*\)"',
                     lambda m: '{0}="#{1:02x}{2:02x}{3:02x}" {0}-opacity="{4}"'.format(
                         m.group(1), int(m.group(2)), int(m.group(3)), int(m.group(4)), m.group(5)), svg)
        ((self.out or OUT) / f"{self.slug}.svg").write_text(svg)


# =========================================================== components
d = D("components", 1120, 848,
      "dce components: Kubernetes, the DCE driver, the SDK and app code",
      "The user keeps model.xlsx and CSV data in a folder on a Windows share and starts a run with the dce CLI (or "
      "kubectl); inside Kubernetes the DCE driver's HTTP API creates a DagRun object, its controller watches DagRuns and "
      "starts a durable DBOS workflow per run, checkpointed in Postgres, and its Job executor asks the API server for one "
      "Job per task attempt; task pods run app code, Python with the optional dce-sdk or a plain Go binary, reading and "
      "writing Arrow files on the data volume and the Excel folder on the SMB share.",
      "DCE · COMPONENTS", "Your code in pods, DCE around it, Kubernetes underneath")
d.zone(240, 136, 848, 600, "KUBERNETES · NAMESPACE DCE")
d.zone(264, 168, 368, 352, "DCE DRIVER · dce/")
d.zone(672, 360, 392, 200, "TASK PODS · apps/")
# you
d.arrow("M 208,440 H 248 Q 256,440 256,432 V 252 Q 256,244 264,244 H 288", LINK)       # CLI -> HTTP API
d.label(248, 440, "DCE RUN", "below")
d.arrow("M 32,200 H 24 Q 16,200 16,208 V 760 Q 16,768 24,768 H 956 Q 964,768 964,760 V 680", MUTED, dashed=True, start=True)
d.label(540, 768, "THE SAME FOLDER: \\\\SHARE\\SCR-2026Q4", "below")
# driver
d.arrow("M 364,204 V 188 H 752 Q 760,188 760,196 V 208", LINK)                         # API -> DagRun
d.label(560, 188, "CREATE DAGRUN")
d.arrow("M 608,244 H 680", LINK, start=True)                                           # controller <-> apiserver
d.label(644, 244, "WATCH", "below")
d.arrow("M 532,284 V 312", MUTED)
d.label(532, 298, "START · CANCEL", "right")
d.arrow("M 448,392 V 420", MUTED)
d.label(448, 406, "EACH ATTEMPT", "right")
d.arrow("M 608,460 H 648 Q 656,460 656,452 V 296 Q 656,288 664,288 H 680", LINK)       # executor -> apiserver
d.label(616, 418, "CREATE JOB")
d.arrow("M 448,520 V 576", MUTED, start=True)
d.label(448, 548, "CHECKPOINT · REPLAY", "right")
# kubernetes -> pods -> storage
d.arrow("M 824,304 V 400", LINK)
d.label(824, 332, "ONE POD PER ATTEMPT", "right")
d.arrow("M 776,560 V 600", MUTED, start=True)
d.label(776, 580, "ARROW FILES", "left")
d.arrow("M 964,560 V 600", MUTED, start=True)
d.label(964, 580, "READ · PUBLISH", "right")
d.node(32, 160, 176, 80, "input", "Excel folder", ["model.xlsx · data/*.csv", "results/<run>/"], tag="YOU")
d.node(32, 400, 176, 80, "input", "dce CLI", ["dce run dagrun.yaml", "or kubectl create -f"], tag="YOU")
d.node(288, 204, 152, 80, "focal", "HTTP API", ["for the CLI", "serves output files"], tag="SERVER")
d.node(456, 204, 152, 80, "focal", "Controller", ["watch DagRuns", "status · events"], tag="KUBE")
d.node(288, 312, 320, 80, "focal", "Engine: DBOS workflows", ["run_dag schedules · run_task retries", "queues dce-cpu · dce-gpu"], tag="ENGINE")
d.node(288, 420, 320, 80, "focal", "Job executor", ["one Kubernetes Job per attempt", "task contract: env, files, exit code"], tag="KUBE")
d.node(288, 576, 320, 80, "store", "Postgres", ["DBOS checkpoints", "control state only, never data"], tag="STATE")
d.node(680, 208, 176, 96, "external", "kube-apiserver", ["DagRun CRD", "Jobs · Events"], tag="K8S")
d.node(688, 400, 176, 120, "backend", "Python pod", ["apps/actuarial", "+ dce-sdk (optional)", "prepare · simulate · report"], tag="PY", stacked=True)
d.node(880, 400, 168, 120, "backend", "Go pod", ["simulate-go", "plain binary, no DCE code", "simulate"], tag="GO", stacked=True)
d.node(688, 600, 176, 80, "store", "Data volume", ["Arrow files", "run/task/attempt-n"], tag="DATA")
d.node(880, 600, 168, 80, "input", "Windows share", ["SMB PVC", "/dce/mnt/share"], tag="SMB")
d.legend(800, [("input", "You / your files"), ("focal", "DCE"), ("backend", "App code"), ("store", "State and data"),
               ("external", "Kubernetes API"), ("api", "API call"), ("back", "Read / write")])
d.render()

# =========================================================== internals
d = D("internals", 1088, 840,
      "dce internals: moving parts",
      "The DagRun controller in the driver turns each DagRun object into a run_dag DBOS workflow and writes progress back "
      "to it; run_dag enqueues ready tasks on per-device queues, run_task workflows run launch and wait steps "
      "against the Kubernetes API, which starts one pod per attempt that reads and writes the data volume; every step "
      "is checkpointed in Postgres and replayed on restart, and finished tasks message their output directory to run_dag.",
      "DCE · INTERNALS", "Two workflows, two queues, one pod per attempt")
d.zone(32, 136, 688, 464, "DRIVER · DCE.ENGINE + DCE.KUBE")
d.zone(768, 136, 288, 464, "KUBERNETES")
d.arrow("M 144,176 V 116 Q 144,108 152,108 H 1064 Q 1072,108 1072,116 V 512 Q 1072,520 1064,520 H 1008",
        LINK, start=True)                                                    # controller <-> apiserver
d.label(600, 108, "WATCH DAGRUNS · WRITE STATUS")
d.arrow("M 224,216 H 296", MUTED)                                            # controller -> run_dag
d.label(260, 216, "START")
d.arrow("M 384,256 V 328", MUTED)
d.label(384, 292, "ENQUEUE READY", "right")
d.arrow("M 472,368 H 536", MUTED)
d.label(504, 368, "DEQUEUE")
d.arrow("M 612,408 V 480", MUTED)
d.label(612, 444, "ATTEMPT N", "right")
d.arrow("M 600,320 V 224 Q 600,216 592,216 H 472", ACC, dashed=True)
d.label(536, 216, "DONE + DIR", color=ACC)
d.arrow("M 688,520 H 816", LINK)
d.label(752, 520, "CREATE · WATCH")
d.arrow("M 912,480 V 408", MUTED)
d.label(912, 444, "START POD", "right")
d.arrow("M 912,320 V 256", MUTED, start=True)
d.label(912, 288, "IN · OUT", "right")
d.arrow("M 612,560 V 696 Q 612,704 604,704 H 472", MUTED)
d.label(540, 704, "CHECKPOINTS", "below")
d.arrow("M 296,696 H 268 Q 260,696 260,688 V 300 Q 260,292 268,292 H 316 Q 324,292 324,284 V 256", ACC, dashed=True)
d.label(260, 480, "REPLAY ON BOOT", "left", ACC)
d.arrow("M 144,256 V 712 Q 144,720 152,720 H 296", MUTED, dashed=True)
d.label(144, 400, "PROGRESS", "left")
d.node(64, 176, 160, 80, "input", "DagRun controller", ["watch + resync", "status · events"], tag="CTRL")
d.node(296, 176, 176, 80, "focal", "run_dag", ["scheduler loop", "max_parallel · fail fast"], tag="WORKFLOW")
d.node(296, 328, 176, 80, "backend", "DBOS queues", ["dce-cpu · dce-gpu", "global pod caps"], tag="QUEUE")
d.node(536, 328, 152, 80, "backend", "run_task", ["attempt loop", "durable backoff"], tag="WORKFLOW", stacked=True)
d.node(536, 480, 152, 80, "backend", "Executor", ["launch · wait", "JobExecutor (k8s)"], tag="STEPS")
d.node(816, 176, 192, 80, "store", "Data volume", ["run/task/attempt-n", "Arrow IPC files"], tag="DATA")
d.node(816, 328, 192, 80, "backend", "Task pod", ["any image · cpu or gpu", "exit 0 = commit"], tag="JOB", stacked=True)
d.node(816, 480, 192, 80, "external", "kube-apiserver", ["DagRun objects", "Job per attempt"], tag="K8S")
d.node(296, 664, 176, 80, "store", "Postgres", ["dbos.workflow_status", "operation_outputs"], tag="STATE")
d.extra.append(f'<text x="1056" y="656" fill="{SOFT}" font-size="14" font-style="italic" font-family="{SERIF}" text-anchor="end">pods never see Postgres;</text>'
               f'<text x="1056" y="676" fill="{SOFT}" font-size="14" font-style="italic" font-family="{SERIF}" text-anchor="end">data never passes through the driver</text>')
d.legend(784, [("focal", "Scheduler"), ("backend", "DBOS / compute"), ("store", "State"), ("external", "K8s API"),
               ("input", "Entry point"), ("api", "API call"), ("back", "Read / status"), ("accd", "Message / replay")])
d.render()
# =========================================================== how to use
d = D("how-to-use", 1088, 640,
      "How to use dce: an Excel model end to end",
      "An actuary puts model.xlsx and CSV data in a folder on a Windows share and runs one command, dce run; DCE runs "
      "the pipeline as a DagRun on Kubernetes in three steps: prepare (read the folder and fit the model, once), "
      "simulate (8 shards of the 400,000 years in parallel, in Python or Go) and report (risk measures, EP curve and "
      "results.xlsx, which needs every shard); the workbook comes back to the share and to the user's machine, and "
      "changing an assumption and running again gives a new results folder.",
      "DCE · HOW TO USE", "Excel in, Excel out, one command in between", out=E2E)
d.zone(32, 376, 1024, 168, "3 · DCE PIPELINE")
# user steps
d.arrow("M 256,208 H 352", MUTED)                                             # prepare -> run
d.arrow("M 576,208 H 832", LINK, dashed=True)                                 # run -> results (download)
d.label(704, 208, "DOWNLOADS RESULTS")
d.arrow("M 464,264 V 376", LINK)                                              # run -> pipeline
d.label(464, 320, "CREATES A DAGRUN", "right")
d.arrow("M 176,264 V 432", MUTED, dashed=True)                                # share -> prepare
d.label(176, 320, "READS THE FOLDER", "right")
d.arrow("M 944,432 V 264", MUTED)                                             # report -> results
d.label(944, 320, "WRITES BACK", "left")
d.arrow("M 944,152 V 132 Q 944,124 936,124 H 152 Q 144,124 144,132 V 152", ACC, dashed=True)
d.label(544, 124, "CHANGE AN ASSUMPTION, RUN AGAIN", color=ACC)
# pipeline: one box per step, each with the reason it is a step of its own
d.arrow("M 328,480 H 416", MUTED)
d.arrow("M 672,480 H 760", MUTED)
d.node(72, 432, 256, 96, "backend", "prepare", ["model.xlsx + CSV → fitted model", "once per run, checkable"], tag="PY")
d.node(416, 432, 256, 96, "backend", "simulate × 8", ["400,000 years, 8 pods at once", "Python, or Go: same files"], tag="PY | GO", stacked=True)
d.node(760, 432, 256, 96, "backend", "report", ["risk · EP curve → results.xlsx", "needs every shard"], tag="PY")
d.node(32, 152, 224, 112, "input", "Excel model + CSV data", ["\\\\share\\scr-2026q4\\", "model.xlsx · data/*.csv"], tag="1 · YOUR FOLDER")
d.node(352, 152, 224, 112, "focal", "dce run dagrun.yaml", ["or: kubectl create -f", "one line per change"], tag="2 · RUN")
d.node(832, 152, 224, 112, "focal", "results.xlsx", ["share: results/<run>/", "local: ./results/<run>/"], tag="4 · READ RESULTS")
d.legend(592, [("input", "Your files"), ("focal", "What you do / get"), ("backend", "Pipeline step"),
               ("api", "Kubernetes / API"), ("back", "Read / copy"), ("accd", "Iterate")])
d.render()
print("ok")
