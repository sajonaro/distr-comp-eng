"""Generate the example inputs an actuary would bring: model.xlsx plus three CSV files.

    uv run python apps/actuarial/e2e/make_inputs.py     # writes apps/actuarial/e2e/inputs/

The data is synthetic, drawn from known "true" parameters (TRUE below), so you can check
that the pipeline's calibration recovers them. In real use these files come from the
policy admin and claims systems, and the actuary edits model.xlsx by hand.
"""

from __future__ import annotations

import csv
from pathlib import Path

import numpy as np
from openpyxl import Workbook
from openpyxl.styles import Alignment, Font, PatternFill
from openpyxl.worksheet.datavalidation import DataValidation

OUT = Path(__file__).parent / "inputs"
YEARS = range(2016, 2026)        # claims history
INFLATION = 0.03                 # true claims inflation per year
# line: policies now, claims per policy-year, severity mean (2025 money), severity cv
TRUE = {
    "motor":     (8000, 0.100, 4_000, 1.5),
    "property":  (1500, 0.100, 35_000, 3.0),
    "liability": (1200, 0.050, 60_000, 4.0),
    "marine":    (250, 0.100, 120_000, 2.5),
}
HEAD = Font(bold=True, color="FFFFFF")
FILL = PatternFill("solid", fgColor="4F5D75")
INPUT = PatternFill("solid", fgColor="FFF2CC")  # cells the actuary is expected to edit


def lognormal(rng, mean, cv, n):
    s2 = np.log1p(cv * cv)
    return rng.lognormal(np.log(mean) - s2 / 2, np.sqrt(s2), n)


def write_csvs(rng) -> None:
    (OUT / "data").mkdir(parents=True, exist_ok=True)
    with open(OUT / "data" / "policies.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["policy_id", "line", "sum_insured", "annual_premium"])
        pid = 0
        for line, (n, freq, sev, _) in TRUE.items():
            si = np.round(lognormal(rng, sev * 40, 1.0, n), -3)
            for s in si:
                pid += 1
                w.writerow([f"P{pid:06d}", line, int(s), round(freq * sev * 1.35 * s / (sev * 40), 2)])
    with open(OUT / "data" / "exposure.csv", "w", newline="") as f, \
            open(OUT / "data" / "claims.csv", "w", newline="") as g:
        we, wc = csv.writer(f), csv.writer(g)
        we.writerow(["year", "line", "policies"])
        wc.writerow(["claim_id", "accident_year", "line", "amount"])
        cid = 0
        for year in YEARS:
            for line, (n_now, freq, sev, cv) in TRUE.items():
                n = int(n_now * (0.75 + 0.025 * (year - YEARS[0])))  # the book grew over time
                we.writerow([year, line, n])
                k = rng.poisson(freq * n)
                deflate = (1 + INFLATION) ** (year - 2025)          # older claims were cheaper
                for amount in lognormal(rng, sev * deflate, cv, k):
                    cid += 1
                    wc.writerow([f"C{cid:07d}", year, line, round(float(amount), 2)])


def header(ws, cols, widths) -> None:
    ws.append(cols)
    for c, wdt in zip(ws[1], widths):
        c.font, c.fill = HEAD, FILL
        ws.column_dimensions[c.column_letter].width = wdt
    ws.freeze_panes = "A2"


def write_model() -> None:
    wb = Workbook()
    ws = wb.active
    ws.title = "Settings"
    header(ws, ["setting", "value", "meaning"], [22, 14, 70])
    for row in [
        ("currency", "EUR", "reporting currency"),
        ("target_year", 2026, "the year being modelled; history is trended to it"),
        ("claims_inflation", 0.03, "annual severity trend applied to historical claims"),
        ("simulated_years", 400_000, "Monte Carlo sample size (split across the run's shards)"),
        ("seed", 2026, "random seed: same seed + same inputs = same results"),
        ("common_shock_var", 0.04, "variance of the shock shared by all lines (0 = independent)"),
    ]:
        ws.append(row)
        ws.cell(ws.max_row, 2).fill = INPUT

    ws = wb.create_sheet("Lines")
    header(ws, ["line", "frequency", "severity_mean", "severity_cv", "shock_share",
                "xl_retention", "xl_limit", "notes"], [12, 12, 15, 13, 13, 14, 13, 50])
    for row in [
        ("motor", None, None, None, 0.6, 250_000, 2_000_000, "frequency/severity fitted from history"),
        ("property", None, None, None, 0.9, 1_000_000, 10_000_000, "weather-driven: high shock share"),
        ("liability", None, None, 4.0, 0.3, 1_500_000, 5_000_000, "cv fixed by expert judgement (thin tail data)"),
        ("marine", None, None, None, 0.5, 2_000_000, 8_000_000, ""),
    ]:
        ws.append(row)
        for col in range(2, 8):
            ws.cell(ws.max_row, col).fill = INPUT
    for col in "BCD":
        for c in ws[col][1:]:
            c.number_format = "#,##0.00"
    for col in "FG":
        for c in ws[col][1:]:
            c.number_format = "#,##0"
    dv = DataValidation(type="decimal", operator="between", formula1="0", formula2="1")
    dv.add("E2:E50")
    ws.add_data_validation(dv)

    ws = wb.create_sheet("Read me")
    ws.column_dimensions["A"].width = 110
    for line in [
        "One-year aggregate loss model (collective risk model) for the DCE pipeline.",
        "",
        "Settings: global assumptions. Lines: one row per line of business.",
        "Lines.frequency / severity_mean / severity_cv: leave blank to fit them from the data files;",
        "  fill in a value to override the fit (the results workbook shows both).",
        "  frequency = expected claims next year; fitted as claims per policy-year x current policies.",
        "shock_share: how much of the line's frequency moves with the common shock (0..1).",
        "xl_retention / xl_limit: per-risk excess of loss reinsurance, 'limit xs retention'.",
        "",
        "Data files (folder data/): policies.csv (current portfolio), exposure.csv (policy counts",
        "by past year), claims.csv (historical claims). Yellow cells are meant to be edited.",
    ]:
        ws.append([line])
    ws["A1"].font = Font(bold=True, size=13)
    for c in ws["A"]:
        c.alignment = Alignment(wrap_text=False)
    wb.save(OUT / "model.xlsx")


if __name__ == "__main__":
    rng = np.random.default_rng(7)
    write_csvs(rng)
    write_model()
    for p in sorted(OUT.rglob("*.*")):
        print(f"{p.stat().st_size:>10,}  {p.relative_to(OUT.parent)}")
