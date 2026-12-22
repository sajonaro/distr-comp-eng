"""The model without DCE: inputs, calibration and the Monte Carlo."""

from pathlib import Path

import numpy as np
import pytest
from openpyxl import load_workbook

from actuarial import calibration, inputs, montecarlo

INPUTS = Path(__file__).parent.parent / "e2e" / "inputs"
PORTFOLIO = {"currency": "EUR", "simulated_years": 1000, "seed": 1, "common_shock_var": 0.04, "lines": [
    {"name": "motor", "freq": 800, "sev_mean": 4_000, "sev_cv": 1.5, "shock": 0.6,
     "xl_retention": 250_000, "xl_limit": 2_000_000},
    {"name": "marine", "freq": 25, "sev_mean": 120_000, "sev_cv": 2.5, "shock": 0.5,
     "xl_retention": 2_000_000, "xl_limit": 8_000_000}]}


def test_calibration_recovers_the_true_parameters_and_keeps_overrides():
    model = inputs.read_workbook(INPUTS / "model.xlsx")
    rows = {r["line"]: r for r in calibration.fit(model, inputs.read_data(INPUTS))}
    assert rows["motor"]["used"]["frequency"] == pytest.approx(800, rel=0.05)      # true 0.1 x 8000
    assert rows["motor"]["used"]["severity_mean"] == pytest.approx(4000, rel=0.05)
    assert rows["liability"]["overridden"] == ["severity_cv"]                      # set in model.xlsx
    assert rows["liability"]["used"]["severity_cv"] == 4.0


def test_workbook_errors_speak_to_the_user(tmp_path):
    wb = load_workbook(INPUTS / "model.xlsx")
    wb["Settings"]["B5"] = "lots"  # simulated_years
    wb.save(tmp_path / "model.xlsx")
    with pytest.raises(inputs.ModelError, match="simulated_years' must be int"):
        inputs.read_workbook(tmp_path / "model.xlsx")
    del wb["Lines"]
    wb.save(tmp_path / "model.xlsx")
    with pytest.raises(inputs.ModelError, match="missing sheet 'Lines'"):
        inputs.read_workbook(tmp_path / "model.xlsx")
    with pytest.raises(inputs.ModelError, match="no model.xlsx"):
        inputs.read_workbook(tmp_path / "nope" / "model.xlsx")


def test_same_seed_same_years_so_retries_are_idempotent():
    a = montecarlo.simulate_years(PORTFOLIO, 2000, np.random.default_rng([1, 0]))
    b = montecarlo.simulate_years(PORTFOLIO, 2000, np.random.default_rng([1, 0]))
    c = montecarlo.simulate_years(PORTFOLIO, 2000, np.random.default_rng([1, 1]))
    assert a.equals(b) and not a.equals(c)
    assert a.column_names == ["gross", "net", "motor", "marine"]


def test_mean_matches_theory():
    pf = PORTFOLIO | {"common_shock_var": 0.0}  # E[S] = sum(freq x sev_mean) without the shock
    years = montecarlo.simulate_years(pf, 20_000, np.random.default_rng(0))
    expected = sum(ln["freq"] * ln["sev_mean"] for ln in pf["lines"])
    assert years["gross"].to_numpy().mean() == pytest.approx(expected, rel=0.02)


def test_summary_is_coherent():
    risk = montecarlo.summarize(montecarlo.simulate_years(PORTFOLIO, 20_000, np.random.default_rng(3)))
    g, n = risk["gross"], risk["net"]
    assert g["mean"] <= g["var_0.99"] <= g["var_0.995"] <= g["tvar_0.995"]
    assert n["var_0.995"] <= g["var_0.995"]                  # reinsurance can only help
    assert 0 < risk["diversification_benefit"] < 1
    one_in_200 = next(p for p in risk["ep_curve"] if p["return_period"] == 200)
    assert one_in_200["gross"] == g["var_0.995"]             # 1-in-200 years is VaR 99.5%
