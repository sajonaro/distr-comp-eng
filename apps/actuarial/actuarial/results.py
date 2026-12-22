"""The results the actuary gets back: results.xlsx and a plain-text summary."""

from __future__ import annotations

from pathlib import Path
from typing import Any

from openpyxl import Workbook
from openpyxl.chart import LineChart, Reference
from openpyxl.styles import Font, PatternFill

from actuarial.montecarlo import QUANTILES

HEAD = Font(bold=True, color="FFFFFF")
FILL = PatternFill("solid", fgColor="4F5D75")
MILLION = 1e6


def summary_rows(risk: dict[str, Any]) -> list[tuple[str, float, float]]:
    """(label, gross, net) for the Summary sheet and the text summary."""
    g, n = risk["gross"], risk["net"]
    return [("mean", g["mean"], n["mean"]), ("standard deviation", g["std"], n["std"]),
            *[(f"VaR {q * 100:g}%", g[f"var_{q}"], n[f"var_{q}"]) for q in QUANTILES],
            ("TVaR 99.5%", g["tvar_0.995"], n["tvar_0.995"]),
            ("SCR (VaR 99.5% - mean)", risk["scr_gross"], risk["scr_net"])]


def reinsurance_benefit(risk: dict[str, Any]) -> float:
    return 1 - risk["scr_net"] / risk["scr_gross"]


def _sheet(wb: Workbook, title: str, head: list[str], rows: list[list[Any]], fmt: str = "#,##0"):
    ws = wb.create_sheet(title)
    ws.append(head)
    for cell in ws[1]:
        cell.font, cell.fill = HEAD, FILL
        ws.column_dimensions[cell.column_letter].width = max(14, len(str(cell.value)) + 4)
    ws.column_dimensions["A"].width = 26
    for row in rows:
        ws.append(row)
    for cell in (c for row in ws.iter_rows(min_row=2, min_col=2) for c in row):
        if isinstance(cell.value, float):
            cell.number_format = fmt
    return ws


def _summary(wb: Workbook, risk: dict[str, Any], currency: str, about: dict[str, Any]) -> None:
    ws = _sheet(wb, "Summary", [f"one-year loss, {currency}", "gross", "net of XL"],
                [list(r) for r in summary_rows(risk)])
    ws.append([])
    for label, share in (("diversification benefit", risk["diversification_benefit"]),
                         ("SCR reduction from reinsurance", reinsurance_benefit(risk))):
        ws.append([label, share])
        ws.cell(ws.max_row, 2).number_format = "0.0%"
    ws.append([])
    for item in about.items():
        ws.append(list(item))


def _ep_curve(wb: Workbook, risk: dict[str, Any], currency: str) -> None:
    curve = risk["ep_curve"]
    ws = _sheet(wb, "EP curve", ["1-in-N years", "gross", "net of XL"],
                [[p["return_period"], p["gross"], p["net"]] for p in curve])
    chart = LineChart()
    chart.title, chart.y_axis.title, chart.x_axis.title = f"Loss exceeded once in N years ({currency})", currency, "N"
    chart.add_data(Reference(ws, min_col=2, max_col=3, min_row=1, max_row=len(curve) + 1), titles_from_data=True)
    chart.set_categories(Reference(ws, min_col=1, min_row=2, max_row=len(curve) + 1))
    chart.width, chart.height = 22, 11
    ws.add_chart(chart, "E2")


def _calibration(wb: Workbook, calibration: list[dict[str, Any]]) -> None:
    params = ("frequency", "severity_mean", "severity_cv")
    head = ["line", "policies", "claims (history)",
            *[f"{kind} {p.replace('_', ' ')}" for p in params for kind in ("fitted", "used")], "overridden"]
    rows = [[r["line"], r["policies"], r["claims_in_history"],
             *[r[kind][p] for p in params for kind in ("fitted", "used")], ", ".join(r["overridden"])]
            for r in calibration]
    _sheet(wb, "Calibration", head, rows, fmt="#,##0.00")


def write_workbook(path: Path, risk: dict[str, Any], calibration: list[dict[str, Any]],
                   currency: str, about: dict[str, Any]) -> None:
    """Sheets: Summary, EP curve, By line, Calibration. `about` lists run facts on Summary."""
    wb = Workbook()
    wb.remove(wb.active)
    _summary(wb, risk, currency, about)
    _ep_curve(wb, risk, currency)
    _sheet(wb, "By line", ["line", "standalone gross VaR 99.5%"],
           [[k, v] for k, v in risk["standalone_var_995"].items()])
    _calibration(wb, calibration)
    wb.save(path)


def summary_text(run: str, risk: dict[str, Any], currency: str) -> str:
    return "\n".join([
        f"{run}: {risk['n_years']:,} simulated years, {currency} m",
        f"{'':24}{'gross':>10}{'net of XL':>12}",
        *[f"{label:24}{g / MILLION:>10.2f}{n / MILLION:>12.2f}" for label, g, n in summary_rows(risk)],
        f"diversification benefit {risk['diversification_benefit']:.1%}, "
        f"reinsurance cuts SCR by {reinsurance_benefit(risk):.1%}",
    ]) + "\n"
