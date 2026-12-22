"""The DagRun CRD (deploy/chart/crds/dagruns.yaml) must describe exactly the spec dce/api.py accepts:
a field missing from the CRD is dropped by the API server, an extra one is never used."""

from pathlib import Path

import pytest
import yaml

from dce.api import Cluster, Defaults, NodeSpec, Volume

CRD = yaml.safe_load((Path(__file__).parents[2] / "deploy" / "chart" / "crds" / "dagruns.yaml").read_text())
SPEC = CRD["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]["properties"]
CLUSTER = SPEC["cluster"]["properties"]


@pytest.mark.parametrize("schema, model", [
    (SPEC, {"cancel", "cluster", "nodes"}),
    (CLUSTER, Cluster),
    (CLUSTER["defaults"]["properties"], Defaults),
    (CLUSTER["data"]["properties"], Volume),
    (CLUSTER["mounts"]["additionalProperties"]["properties"], Volume),
    (SPEC["nodes"]["items"]["properties"], NodeSpec),
], ids=["spec", "cluster", "defaults", "data", "mounts", "node"])
def test_crd_matches_the_model(schema, model):
    fields = model if isinstance(model, set) else set(model.model_fields)
    assert set(schema) == fields
