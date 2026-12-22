"""One-year aggregate loss of a non-life portfolio, by Monte Carlo.

Collective risk model per line of business:
    N ~ Poisson(freq x shock)        claims in a simulated year
    X ~ LogNormal(sev_mean, sev_cv)  claim sizes;  gross loss S = sum X
A common shock  shock = 1 - s + s*Z,  Z ~ Gamma(mean 1, var v),  hits every line in the same
year, so lines are positively dependent and diversification is not free.

Reinsurance, per-risk excess of loss "L xs R" on each line:  recovery = min(max(X - R, 0), L).

Solvency II looks at the 99.5% Value-at-Risk of the one-year loss: SCR = VaR 99.5% - mean.
"""

from __future__ import annotations

from typing import Any

import numpy as np
import pyarrow as pa

QUANTILES = (0.9, 0.99, 0.995, 0.999)
RETURN_PERIODS = (10, 20, 50, 100, 200, 500, 1000)  # loss exceeded once in N years
CHUNK = 20_000  # simulated years per vectorised step: bounds memory per shard


def _lognormal(mean: float, cv: float) -> tuple[float, float]:
    sigma2 = np.log1p(cv * cv)
    return float(np.log(mean) - sigma2 / 2), float(np.sqrt(sigma2))


def _line_year(line: dict[str, Any], z: np.ndarray, rng: np.random.Generator) -> tuple[np.ndarray, np.ndarray]:
    """Gross loss and reinsurance recovery of one line, for each of len(z) years."""
    s = float(line["shock"])
    counts = rng.poisson(line["freq"] * (1.0 - s + s * z))
    severity = rng.lognormal(*_lognormal(line["sev_mean"], line["sev_cv"]), size=int(counts.sum()))
    year = np.repeat(np.arange(len(z)), counts)
    recovery = np.clip(severity - line["xl_retention"], 0.0, line["xl_limit"])
    return (np.bincount(year, weights=severity, minlength=len(z)),
            np.bincount(year, weights=recovery, minlength=len(z)))


def simulate_years(portfolio: dict[str, Any], n: int, rng: np.random.Generator) -> pa.Table:
    """n simulated years: one row each, columns gross, net and one gross column per line."""
    lines, v = portfolio["lines"], float(portfolio["common_shock_var"])
    gross, net = np.zeros(n), np.zeros(n)
    by_line = np.zeros((len(lines), n), dtype=np.float32)
    for start in range(0, n, CHUNK):
        rows = slice(start, min(start + CHUNK, n))
        size = rows.stop - rows.start
        z = rng.gamma(1.0 / v, v, size=size) if v > 0 else np.ones(size)
        for j, line in enumerate(lines):
            g, r = _line_year(line, z, rng)
            gross[rows] += g
            net[rows] += g - r
            by_line[j, rows] = g
    return pa.table({"gross": gross, "net": net, **{ln["name"]: by_line[j] for j, ln in enumerate(lines)}})


def _quantile(sorted_x: np.ndarray, q: float) -> float:
    return float(sorted_x[min(int(q * len(sorted_x)), len(sorted_x) - 1)])


def risk_measures(x: np.ndarray) -> dict[str, float]:
    x = np.sort(x)
    out = {"mean": float(x.mean()), "std": float(x.std())}
    for q in QUANTILES:
        out[f"var_{q}"] = _quantile(x, q)
        out[f"tvar_{q}"] = float(x[int(q * len(x)):].mean())
    return out


def ep_curve(gross: np.ndarray, net: np.ndarray) -> list[dict[str, float]]:
    """Loss exceeded once in N years, gross and net. 1-in-200 is the VaR 99.5%."""
    g, n = np.sort(gross), np.sort(net)
    return [{"return_period": rp, "gross": _quantile(g, 1 - 1 / rp), "net": _quantile(n, 1 - 1 / rp)}
            for rp in RETURN_PERIODS]


def summarize(years: pa.Table) -> dict[str, Any]:
    """Everything the results report shows, from all simulated years."""
    gross, net = years["gross"].to_numpy(), years["net"].to_numpy()
    g, n = risk_measures(gross), risk_measures(net)
    standalone = {name: risk_measures(years[name].to_numpy().astype(np.float64))["var_0.995"]
                  for name in years.column_names if name not in ("gross", "net")}
    total = sum(standalone.values())
    return {
        "n_years": len(gross), "gross": g, "net": n,
        "scr_gross": g["var_0.995"] - g["mean"], "scr_net": n["var_0.995"] - n["mean"],
        "standalone_var_995": standalone,
        "diversification_benefit": 1.0 - g["var_0.995"] / total if total else 0.0,
        "ep_curve": ep_curve(gross, net),
    }
