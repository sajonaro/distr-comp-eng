"""Calibration: fit frequency and severity per line from the data, then apply the workbook.

    frequency      claims per policy-year in the history x policies in force now
    severity       mean and CV of claims, trended to the target year with claims inflation

A value filled in on the Lines sheet overrides the fit; a blank one uses it.
"""

from __future__ import annotations

from typing import Any

import pyarrow as pa
import pyarrow.compute as pc

from actuarial.inputs import FITTABLE, ModelError


def _by_line(table: pa.Table, column: str, agg: str) -> dict[str, float]:
    g = table.group_by("line").aggregate([(column, agg)])
    return dict(zip(g["line"].to_pylist(), g[f"{column}_{agg}"].to_pylist()))


def _trended(claims: pa.Table, target_year: int, inflation: float) -> pa.Table:
    years = pc.subtract(target_year, claims["accident_year"]).cast(pa.float64())
    return claims.append_column("trended", pc.multiply(claims["amount"], pc.power(1 + inflation, years)))


def fit(model: dict[str, Any], data: dict[str, pa.Table]) -> list[dict[str, Any]]:
    """One row per line: the fitted value and the value used for each fittable parameter."""
    s = model["settings"]
    claims = _trended(data["claims"], s["target_year"], s["claims_inflation"])
    policies = _by_line(data["policies"], "policy_id", "count")
    policy_years = _by_line(data["exposure"], "policies", "sum")
    n_claims = _by_line(claims, "claim_id", "count")
    sev_mean = _by_line(claims, "trended", "mean")
    sev_std = _by_line(claims, "trended", "stddev")

    rows = []
    for line in model["lines"]:
        name = line["line"]
        if name not in policies or name not in n_claims:
            raise ModelError(f"line {name!r} from model.xlsx has no policies or no claims in the data")
        fitted = {"frequency": n_claims[name] / policy_years[name] * policies[name],
                  "severity_mean": sev_mean[name],
                  "severity_cv": sev_std[name] / sev_mean[name]}
        overridden = [k for k in FITTABLE if line[k] is not None]
        rows.append({
            "line": name, "policies": policies[name], "claims_in_history": n_claims[name],
            "fitted": fitted,
            "used": {k: float(line[k]) if k in overridden else fitted[k] for k in FITTABLE},
            "overridden": overridden,
            **{k: line[k] for k in ("shock_share", "xl_retention", "xl_limit")},
        })
    return rows


def portfolio(model: dict[str, Any], calibration: list[dict[str, Any]]) -> dict[str, Any]:
    """What the simulation needs: run settings plus the parameters used per line."""
    s = model["settings"]
    return {
        "currency": s["currency"], "simulated_years": s["simulated_years"], "seed": s["seed"],
        "common_shock_var": s["common_shock_var"],
        "lines": [{"name": r["line"], "freq": r["used"]["frequency"], "sev_mean": r["used"]["severity_mean"],
                   "sev_cv": r["used"]["severity_cv"], "shock": r["shock_share"],
                   "xl_retention": r["xl_retention"], "xl_limit": r["xl_limit"]} for r in calibration],
    }
