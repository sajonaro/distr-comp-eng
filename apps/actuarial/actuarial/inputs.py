"""The actuary's folder: model.xlsx (assumptions) and data/*.csv (history).

    model.xlsx   sheet Settings: setting | value
                 sheet Lines:    one row of assumptions per line of business
    data/        policies.csv, exposure.csv, claims.csv

DCE reads the values Excel saved, not formulas. Every problem is reported as a ModelError,
phrased for the person who edits the workbook.
"""

from __future__ import annotations

from pathlib import Path
from typing import Any

import pyarrow as pa
import pyarrow.csv as pcsv
from openpyxl import load_workbook

SETTINGS = {"currency": str, "target_year": int, "claims_inflation": float,
            "simulated_years": int, "seed": int, "common_shock_var": float}
FITTABLE = ("frequency", "severity_mean", "severity_cv")  # blank in the workbook = fit from data
REQUIRED = ("shock_share", "xl_retention", "xl_limit")    # must be filled in
LINE_COLUMNS = ("line", *FITTABLE, *REQUIRED)
CSV_SCHEMAS = {
    "policies": {"policy_id": pa.string(), "line": pa.string(), "sum_insured": pa.float64(),
                 "annual_premium": pa.float64()},
    "exposure": {"year": pa.int32(), "line": pa.string(), "policies": pa.int64()},
    "claims": {"claim_id": pa.string(), "accident_year": pa.int32(), "line": pa.string(),
               "amount": pa.float64()},
}


class ModelError(ValueError):
    """A problem in the user's inputs."""


def _rows(ws) -> list[dict[str, Any]]:
    """A sheet as dicts keyed by its lower-cased header row; blank rows skipped."""
    head, *body = ws.iter_rows(values_only=True)
    keys = [str(h).strip().lower() if h is not None else "" for h in head]
    return [dict(zip(keys, row)) for row in body if any(v is not None for v in row)]


def _settings(rows: list[dict[str, Any]], where: str) -> dict[str, Any]:
    raw = {str(r["setting"]).strip(): r.get("value") for r in rows if r.get("setting")}
    out = {}
    for key, typ in SETTINGS.items():
        if raw.get(key) is None:
            raise ModelError(f"{where}: no value for {key!r}")
        try:
            out[key] = typ(raw[key])
        except (TypeError, ValueError):
            raise ModelError(f"{where}: {key!r} must be {typ.__name__}, got {raw[key]!r}") from None
    return out


def _lines(rows: list[dict[str, Any]], where: str) -> list[dict[str, Any]]:
    missing = [c for c in LINE_COLUMNS if not rows or c not in rows[0]]
    if missing:
        raise ModelError(f"{where}: needs columns {list(LINE_COLUMNS)}, missing {missing}")
    for r in rows:
        empty = [c for c in REQUIRED if r[c] is None]
        if empty:
            raise ModelError(f"{where}, line {r['line']!r}: {', '.join(empty)} is empty")
    return [{c: r[c] for c in LINE_COLUMNS} for r in rows]


def read_workbook(path: Path) -> dict[str, Any]:
    if not path.exists():
        raise ModelError(f"no {path.name} in {path.parent}")
    wb = load_workbook(path, data_only=True)  # data_only: the values Excel computed
    missing = [s for s in ("Settings", "Lines") if s not in wb.sheetnames]
    if missing:
        raise ModelError(f"{path.name}: missing sheet {missing[0]!r} (has {wb.sheetnames})")
    return {"settings": _settings(_rows(wb["Settings"]), f"{path.name}, sheet Settings"),
            "lines": _lines(_rows(wb["Lines"]), f"{path.name}, sheet Lines")}


def read_data(folder: Path) -> dict[str, pa.Table]:
    tables = {}
    for name, schema in CSV_SCHEMAS.items():
        path = folder / "data" / f"{name}.csv"
        if not path.exists():
            raise ModelError(f"missing data file {path}")
        options = pcsv.ConvertOptions(column_types=schema, include_columns=list(schema))
        tables[name] = pcsv.read_csv(path, convert_options=options)
    return tables
